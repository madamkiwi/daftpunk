package reports_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/reports"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

// fakePoster keeps status updates in memory. With lose set, the update is posted but the answer
// is lost, as when a connection drops after GitHub acted.
type fakePoster struct {
	mu      sync.Mutex
	updates []ghcli.StatusUpdate
	creates int
	lose    bool
	refuse  bool
	status  string
}

func (f *fakePoster) RecentStatusUpdates(context.Context, string) ([]ghcli.StatusUpdate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ghcli.StatusUpdate{}, f.updates...), nil
}

func (f *fakePoster) CreateStatusUpdate(_ context.Context, _, body, status, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	if f.refuse {
		return "", &ghcli.Error{Status: 422, Stderr: "Body is too long", Err: errors.New("GraphQL refused")}
	}
	id := "PVTSU_" + string(rune('a'+len(f.updates)))
	f.updates = append(f.updates, ghcli.StatusUpdate{ID: id, Body: body})
	f.status = status
	if f.lose {
		f.lose = false
		return "", errors.New("connection reset by peer")
	}
	return id, nil
}

type env struct {
	t       *testing.T
	app     *startup.App
	svc     *reports.Service
	gh      *fakePoster
	project string
}

func setup(t *testing.T) *env {
	t.Helper()
	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	en := &env{t: t, app: app, gh: &fakePoster{}}
	en.svc = &reports.Service{Pool: app.Pool, Settings: app.Settings, GitHub: en.gh}
	if err := app.Pool.QueryRow(context.Background(), `INSERT INTO projects (github_id, owner, number, title) VALUES ('PVT_9', 'acme', 1, 'Roadmap')
		RETURNING id::text`).Scan(&en.project); err != nil {
		t.Fatal(err)
	}
	return en
}

func (en *env) ticket(n int, state string, extra ...string) string {
	en.t.Helper()
	var id string
	if err := en.app.Pool.QueryRow(context.Background(), `INSERT INTO tickets (project_id, item_id, kind, repo_owner, repo_name, issue_number,
		url, title, state) VALUES ($1::uuid, $2, 'issue', 'acme', 'widgets', $3::int, 'https://github.com/acme/widgets/issues/' || $3::text, $4, $5)
		RETURNING id::text`, en.project, "i"+string(rune('0'+n)), n, "Ticket "+string(rune('0'+n)), state).Scan(&id); err != nil {
		en.t.Fatal(err)
	}
	for _, sql := range extra {
		if _, err := en.app.Pool.Exec(context.Background(), sql, id); err != nil {
			en.t.Fatal(err)
		}
	}
	return id
}

func count(p reports.Preview, key string) int {
	for _, s := range p.Sections {
		if s.Key == key {
			return len(s.Items)
		}
	}
	return -1
}

func TestPreviewSectionsAndHealth(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	en.ticket(1, "closed", `INSERT INTO ticket_events (ticket_id, kind, source) VALUES ($1::uuid, 'closed', 'workflow')`)
	en.ticket(2, "validated", `INSERT INTO ticket_events (ticket_id, kind, source, detail) VALUES ($1::uuid, 'merged', 'dispatcher',
		'{"pullRequest":"https://github.com/acme/widgets/pull/7"}')`,
		`UPDATE tickets SET pr_number = 7, pr_url = 'https://github.com/acme/widgets/pull/7' WHERE id = $1::uuid`)
	en.ticket(3, "awaiting_validation")
	en.ticket(4, "executing")

	p, err := en.svc.Build(ctx, en.project)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]int{"done": 1, "merged": 1, "in_review": 1, "open_prs": 1, "in_progress": 1, "blocked": 0, "new": 4} {
		if got := count(p, key); got != want {
			t.Errorf("%s: %d, want %d", key, got, want)
		}
	}
	if p.Suggested != "ON_TRACK" {
		t.Errorf("work moved and nothing is blocked: %s (%s)", p.Suggested, p.Reason)
	}
	for _, want := range []string{"**Roadmap: status since", "### Done (1)", "[acme/widgets#1](https://github.com/acme/widgets/issues/1) Ticket 1",
		"([pull request](https://github.com/acme/widgets/pull/7))", "### Blocked (0)\n\nNone.", "### Agent activity"} {
		if !strings.Contains(p.Body, want) {
			t.Errorf("body lacks %q:\n%s", want, p.Body)
		}
	}

	// Anything blocked makes it at risk.
	en.ticket(5, "awaiting_input")
	if p, _ = en.svc.Build(ctx, en.project); p.Suggested != "AT_RISK" || !strings.Contains(p.Reason, "1 ticket is blocked") {
		t.Errorf("blocked: %s (%s)", p.Suggested, p.Reason)
	}

	// Nothing moving for a week makes it off track.
	en.svc.Now = func() time.Time { return time.Now().Add(10 * 24 * time.Hour) }
	if _, err := en.app.Pool.Exec(ctx, `UPDATE tickets SET state = 'draft'`); err != nil {
		t.Fatal(err)
	}
	if p, _ = en.svc.Build(ctx, en.project); p.Suggested != "OFF_TRACK" {
		t.Errorf("idle: %s (%s)", p.Suggested, p.Reason)
	}
}

func TestPostingNeedsTheSwitchAndAdvancesTheWindow(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	en.ticket(1, "executing", `INSERT INTO ticket_events (ticket_id, kind, source) VALUES ($1::uuid, 'phase_started', 'workflow')`)
	if _, err := en.svc.Post(ctx, en.project, "", ""); !errors.Is(err, reports.ErrPostingOff) {
		t.Fatalf("posting is off by default: %v", err)
	}
	if en.gh.creates != 0 {
		t.Fatal("nothing is posted while posting is off")
	}
	if _, err := en.app.Settings.Patch(ctx, []byte(`{"reports":{"postStatusUpdates":true}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := en.svc.Post(ctx, en.project, "SIDEWAYS", ""); err == nil {
		t.Fatal("an unknown health is refused")
	}
	r, err := en.svc.Post(ctx, en.project, "", "Quiet week.")
	if err != nil {
		t.Fatal(err)
	}
	if r.State != "posted" || r.Health != "ON_TRACK" || en.gh.status != "ON_TRACK" {
		t.Fatalf("posted with the suggested health: %+v", r)
	}
	body := en.gh.updates[0].Body
	if !strings.Contains(body, "Quiet week.") || !strings.Contains(body, "<!-- daftpunk:report:"+r.ID+" -->") {
		t.Fatalf("the note and marker are in the body:\n%s", body)
	}
	p, _ := en.svc.Build(ctx, en.project)
	if !p.Since.Equal(r.Until) {
		t.Fatalf("the next report covers what changed since the last posted one: %v vs %v", p.Since, r.Until)
	}
}

// Design rule R9: an update whose outcome is unknown is not posted twice.
func TestPostingAfterAnUnknownOutcome(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	if _, err := en.app.Settings.Patch(ctx, []byte(`{"reports":{"postStatusUpdates":true}}`)); err != nil {
		t.Fatal(err)
	}
	en.gh.lose = true
	r, err := en.svc.Post(ctx, en.project, "AT_RISK", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.State != "unknown" || !strings.Contains(r.Error, "unknown outcome") {
		t.Fatalf("an unknown outcome is recorded: %+v", r)
	}
	r, err = en.svc.Retry(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != "posted" || en.gh.creates != 1 {
		t.Fatalf("the retry found the posted update instead of posting again: %+v creates=%d", r, en.gh.creates)
	}
	if _, err := en.svc.Retry(ctx, r.ID); err == nil {
		t.Fatal("a posted report cannot be retried")
	}

	en.gh.refuse = true
	r, err = en.svc.Post(ctx, en.project, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.State != "rejected" || !strings.Contains(r.Error, "refused") {
		t.Fatalf("a refusal is recorded: %+v", r)
	}
	list, _ := en.svc.List(ctx, en.project)
	if len(list) != 2 {
		t.Fatalf("both reports are listed: %d", len(list))
	}
}
