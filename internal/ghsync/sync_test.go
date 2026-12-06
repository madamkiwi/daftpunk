package ghsync_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/ghsync"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

// fakeReader serves one project that a test can change between passes.
type fakeReader struct {
	mu      sync.Mutex
	project *ghcli.Project
	err     error
}

func (f *fakeReader) ProjectSnapshot(_ context.Context, owner string, number int) (*ghcli.Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	cp := *f.project
	cp.Items = append([]ghcli.ProjectItem{}, f.project.Items...)
	return &cp, nil
}

func (f *fakeReader) ListProjects(context.Context) ([]ghcli.ProjectSummary, error) { return nil, nil }

func (f *fakeReader) edit(fn func(p *ghcli.Project)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.project)
}

func issue(item string, number int, state, status string, extra func(*ghcli.ProjectItem)) ghcli.ProjectItem {
	it := ghcli.ProjectItem{ID: item, Type: "ISSUE", IssueID: "I_" + item, Owner: "acme", Repo: "widgets", Number: number,
		URL: "https://github.com/acme/widgets/issues/" + itoa(number), Title: "Issue " + itoa(number), State: state,
		Fields: map[string]string{"Status": status}}
	if extra != nil {
		extra(&it)
	}
	return it
}

func itoa(n int) string { return strconv.Itoa(n) }

func sampleProject() *ghcli.Project {
	return &ghcli.Project{
		ID: "PVT_1", Owner: "acme", OwnerType: "Organization", Number: 1, Title: "Roadmap", URL: "https://github.com/orgs/acme/projects/1",
		StatusFieldID: "F1",
		StatusOptions: []ghcli.Option{{ID: "a", Name: "Todo"}, {ID: "b", Name: "In Progress"}, {ID: "c", Name: "In review"},
			{ID: "d", Name: "Done"}, {ID: "e", Name: "Parked"}},
		Items: []ghcli.ProjectItem{
			issue("item1", 1, "OPEN", "Todo", func(it *ghcli.ProjectItem) { it.Fields["Priority"] = "0"; it.IssueType = "Bug" }),
			issue("item2", 2, "OPEN", "In Progress", func(it *ghcli.ProjectItem) {
				it.Labels = []string{"P1", "spike"}
				it.BlockedBy = []ghcli.Blocker{{Owner: "acme", Repo: "widgets", Number: 1, State: "OPEN", Title: "Issue 1"},
					{Owner: "acme", Repo: "other", Number: 9, State: "CLOSED", Title: "Elsewhere"}}
			}),
			issue("item3", 3, "OPEN", "In review", nil),
			issue("item4", 4, "OPEN", "Done", nil),
			// A closed issue is closed, whatever the board says.
			issue("item5", 5, "CLOSED", "In Progress", func(it *ghcli.ProjectItem) { it.StateReason = "NOT_PLANNED" }),
			{ID: "item6", Type: "DRAFT_ISSUE", Title: "An idea", Body: "Not an issue yet", Fields: map[string]string{"Status": "Todo"}},
			{ID: "item7", Type: "PULL_REQUEST", Title: "A pull request on the board", Fields: map[string]string{}},
			{ID: "item8", Type: "ISSUE", IssueID: "I_8", Owner: "acme", Repo: "docs", Number: 8, State: "OPEN", Title: "Docs",
				Fields: map[string]string{"Status": "Parked"}},
		},
	}
}

func setup(t *testing.T) (*startup.App, *ghsync.Service, *fakeReader) {
	t.Helper()
	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	if _, err := app.Settings.Patch(context.Background(), []byte(`{"github":{"projects":[{"owner":"acme","number":1}]}}`)); err != nil {
		t.Fatal(err)
	}
	fr := &fakeReader{project: sampleProject()}
	svc := &ghsync.Service{Pool: app.Pool, Gh: fr, Settings: app.Settings}
	return app, svc, fr
}

func pass(t *testing.T, svc *ghsync.Service) ghsync.PassResult {
	t.Helper()
	res, err := svc.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func byItem(t *testing.T, app *startup.App) map[string]map[string]any {
	t.Helper()
	rows, err := app.Pool.Query(context.Background(), `SELECT item_id, kind, state, priority, type, removed_at IS NOT NULL,
		status_option FROM tickets`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]map[string]any{}
	for rows.Next() {
		var item, kind, state, priority, typ, status string
		var removed bool
		if err := rows.Scan(&item, &kind, &state, &priority, &typ, &removed, &status); err != nil {
			t.Fatal(err)
		}
		out[item] = map[string]any{"kind": kind, "state": state, "priority": priority, "type": typ, "removed": removed,
			"status": status}
	}
	return out
}

func TestFollowedProjectBecomesTickets(t *testing.T) {
	app, svc, _ := setup(t)
	ctx := context.Background()
	if res := pass(t, svc); res.Projects != 1 || res.Failed != 0 {
		t.Fatalf("pass: %+v", res)
	}

	projects, err := svc.ListProjects(ctx, false)
	if err != nil || len(projects) != 1 {
		t.Fatalf("projects: %v %+v", err, projects)
	}
	p := projects[0]
	if p.DispatchEnabled || !p.Followed || p.Title != "Roadmap" {
		t.Fatalf("a followed project starts with dispatch off: %+v", p)
	}
	if len(p.Repos) != 2 || !p.Repos[0].Primary || p.Repos[0].Name != "widgets" {
		t.Fatalf("the repository with the most issues is primary: %+v", p.Repos)
	}
	for _, o := range p.StatusOptions {
		if o.Name == "Parked" && o.Recognised {
			t.Fatalf("an unknown option is flagged: %+v", o)
		}
	}

	got := byItem(t, app)
	want := map[string]string{"item1": "draft", "item2": "executing", "item3": "awaiting_validation", "item4": "closed",
		"item5": "closed", "item6": "draft", "item8": "draft"}
	for item, state := range want {
		if got[item]["state"] != state {
			t.Errorf("%s: state %v, want %s", item, got[item]["state"], state)
		}
	}
	if _, ok := got["item7"]; ok {
		t.Error("a pull request on the board is not a ticket")
	}
	if got["item6"]["kind"] != "draft" {
		t.Errorf("a draft item is kept as a draft ticket: %v", got["item6"])
	}
	if got["item1"]["priority"] != "P0" || got["item1"]["type"] != "bug" {
		t.Errorf("priority and type from the field and issue type: %v", got["item1"])
	}
	if got["item2"]["priority"] != "P1" || got["item2"]["type"] != "spike" {
		t.Errorf("priority and type from labels: %v", got["item2"])
	}
	if got["item3"]["priority"] != "P2" || got["item3"]["type"] != "task" {
		t.Errorf("defaults: %v", got["item3"])
	}

	// Blocked-by: one blocker is a ticket here, the other is in a repository with no tickets.
	tickets, err := svc.ListTickets(ctx, ghsync.TicketFilter{Query: "#2"})
	if err != nil || len(tickets) != 1 {
		t.Fatalf("find ticket 2: %v %+v", err, tickets)
	}
	if tickets[0].BlockedByOpen != 1 {
		t.Errorf("one open blocker: %d", tickets[0].BlockedByOpen)
	}
	detail, err := svc.GetTicket(ctx, tickets[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.BlockedBy) != 2 {
		t.Fatalf("blocked by: %+v", detail.BlockedBy)
	}
	for _, d := range detail.BlockedBy {
		if (d.Repo == "widgets") != (d.TicketID != nil) {
			t.Errorf("only the blocker that is a ticket here is linked: %+v", d)
		}
	}
	one, _ := svc.ListTickets(ctx, ghsync.TicketFilter{Query: "#1"})
	d1, _ := svc.GetTicket(ctx, one[0].ID)
	if len(d1.Blocks) != 1 || d1.Blocks[0].Number != 2 {
		t.Errorf("issue 1 blocks issue 2: %+v", d1.Blocks)
	}

	// Filters.
	drafts, _ := svc.ListTickets(ctx, ghsync.TicketFilter{Kind: "draft"})
	closed, _ := svc.ListTickets(ctx, ghsync.TicketFilter{State: "closed"})
	if len(drafts) != 1 || len(closed) != 2 {
		t.Errorf("filters: %d drafts, %d closed", len(drafts), len(closed))
	}
	if _, err := svc.ListTickets(ctx, ghsync.TicketFilter{State: "bogus"}); err == nil {
		t.Error("an unknown state is refused")
	}
}

// Design rule R8: an incoming value moves a ticket only when it differs from the last one seen.
func TestUnchangedStatusDoesNotOverwriteState(t *testing.T) {
	app, svc, fr := setup(t)
	ctx := context.Background()
	pass(t, svc)

	// Daftpunk moves ticket 2 on by itself (as the dispatcher will from stage 8).
	if _, err := app.Pool.Exec(ctx, `UPDATE tickets SET state = 'awaiting_validation' WHERE item_id = 'item2'`); err != nil {
		t.Fatal(err)
	}
	pass(t, svc)
	if s := byItem(t, app)["item2"]["state"]; s != "awaiting_validation" {
		t.Fatalf("the same Status read again pulled the ticket back: %v", s)
	}

	// A real change on GitHub applies.
	fr.edit(func(p *ghcli.Project) { p.Items[1].Fields["Status"] = "Todo" })
	pass(t, svc)
	if s := byItem(t, app)["item2"]["state"]; s != "draft" {
		t.Fatalf("a new Status applies: %v", s)
	}

	// Closing the issue closes the ticket whatever its Status, and reopening re-reads the Status.
	fr.edit(func(p *ghcli.Project) { p.Items[1].State = "CLOSED" })
	pass(t, svc)
	if s := byItem(t, app)["item2"]["state"]; s != "closed" {
		t.Fatalf("closed issue: %v", s)
	}
	fr.edit(func(p *ghcli.Project) { p.Items[1].State = "OPEN" })
	pass(t, svc)
	if s := byItem(t, app)["item2"]["state"]; s != "draft" {
		t.Fatalf("reopened issue: %v", s)
	}
}

func TestUnchangedItemsAreNotRewritten(t *testing.T) {
	app, svc, fr := setup(t)
	ctx := context.Background()
	if res := pass(t, svc); res.Changed != 7 {
		t.Fatalf("first pass creates seven tickets: %+v", res)
	}
	var before string
	_ = app.Pool.QueryRow(ctx, `SELECT max(updated_at)::text FROM tickets`).Scan(&before)
	if res := pass(t, svc); res.Changed != 0 {
		t.Fatalf("an unchanged project changes nothing: %+v", res)
	}
	var after string
	_ = app.Pool.QueryRow(ctx, `SELECT max(updated_at)::text FROM tickets`).Scan(&after)
	if before != after {
		t.Fatal("unchanged tickets were rewritten")
	}
	fr.edit(func(p *ghcli.Project) { p.Items[0].Title = "Renamed" })
	if res := pass(t, svc); res.Changed != 1 {
		t.Fatalf("one edited issue changes one ticket: %+v", res)
	}
}

func TestRemovedItemsAndUnfollowedProjects(t *testing.T) {
	app, svc, fr := setup(t)
	ctx := context.Background()
	pass(t, svc)

	fr.edit(func(p *ghcli.Project) { p.Items = p.Items[1:] })
	pass(t, svc)
	if !byItem(t, app)["item1"]["removed"].(bool) {
		t.Fatal("an item that left the project is marked removed")
	}
	list, _ := svc.ListTickets(ctx, ghsync.TicketFilter{})
	for _, tk := range list {
		if tk.IssueNumber != nil && *tk.IssueNumber == 1 {
			t.Fatal("removed tickets are hidden by default")
		}
	}
	withRemoved, _ := svc.ListTickets(ctx, ghsync.TicketFilter{Removed: true})
	if len(withRemoved) != len(list)+1 {
		t.Fatalf("removed tickets on request: %d vs %d", len(withRemoved), len(list))
	}

	// Putting it back clears the mark.
	fr.edit(func(p *ghcli.Project) { p.Items = sampleProject().Items })
	pass(t, svc)
	if byItem(t, app)["item1"]["removed"].(bool) {
		t.Fatal("an item back on the project is no longer removed")
	}

	// Unfollowing keeps the rows but hides the project and its tickets.
	if _, err := app.Settings.Patch(ctx, []byte(`{"github":{"projects":[]}}`)); err != nil {
		t.Fatal(err)
	}
	pass(t, svc)
	if ps, _ := svc.ListProjects(ctx, false); len(ps) != 0 {
		t.Fatalf("unfollowed project still listed: %+v", ps)
	}
	if ps, _ := svc.ListProjects(ctx, true); len(ps) != 1 || ps[0].Followed {
		t.Fatalf("the row is kept: %+v", ps)
	}
	if ts, _ := svc.ListTickets(ctx, ghsync.TicketFilter{}); len(ts) != 0 {
		t.Fatalf("tickets of an unfollowed project are hidden: %d", len(ts))
	}
}

func TestStateMapCorrection(t *testing.T) {
	app, svc, _ := setup(t)
	ctx := context.Background()
	pass(t, svc)
	ps, _ := svc.ListProjects(ctx, false)
	id := ps[0].ID

	// Daftpunk moved ticket 1 on; a correction must not pull it back.
	if _, err := app.Pool.Exec(ctx, `UPDATE tickets SET state = 'executing' WHERE item_id = 'item1'`); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{"Todo": "planning", "Parked": "awaiting_input"}
	p, err := svc.UpdateProject(ctx, id, ghsync.ProjectPatch{StateMap: &m})
	if err != nil {
		t.Fatal(err)
	}
	got := byItem(t, app)
	if got["item8"]["state"] != "awaiting_input" || got["item6"]["state"] != "planning" {
		t.Fatalf("corrections re-map tickets: %v %v", got["item8"], got["item6"])
	}
	if got["item1"]["state"] != "executing" {
		t.Fatalf("a ticket daftpunk moved on keeps its state: %v", got["item1"])
	}
	for _, o := range p.StatusOptions {
		if o.Name == "Parked" && (!o.Corrected || o.State != "awaiting_input") {
			t.Fatalf("option shows its correction: %+v", o)
		}
	}

	// Design rule R2: a patch that sends only the primary repository leaves the mapping alone.
	repo := "acme/docs"
	p, err = svc.UpdateProject(ctx, id, ghsync.ProjectPatch{PrimaryRepo: &repo})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.StateMap) != 2 {
		t.Fatalf("the mapping was cleared by an unrelated patch: %+v", p.StateMap)
	}
	if p.Repos[0].Name != "docs" || !p.Repos[0].Primary {
		t.Fatalf("chosen primary: %+v", p.Repos)
	}
	pass(t, svc)
	p, _ = svc.GetProject(ctx, id)
	if p.Repos[0].Name != "docs" {
		t.Fatalf("a sync does not override the operator's primary: %+v", p.Repos)
	}

	bad := map[string]string{"Todo": "finished"}
	var ie *ghsync.InputError
	if _, err := svc.UpdateProject(ctx, id, ghsync.ProjectPatch{StateMap: &bad}); !errors.As(err, &ie) {
		t.Fatalf("an unknown state is refused: %v", err)
	}
	if _, err := svc.UpdateProject(ctx, "00000000-0000-0000-0000-000000000000", ghsync.ProjectPatch{}); !errors.Is(err, ghsync.ErrNotFound) {
		t.Fatalf("unknown project: %v", err)
	}
}

func TestFailedReadKeepsTickets(t *testing.T) {
	app, svc, fr := setup(t)
	ctx := context.Background()
	pass(t, svc)
	fr.edit(func(*ghcli.Project) {})
	fr.mu.Lock()
	fr.err = errors.New("gh: Bad credentials (HTTP 401)")
	fr.mu.Unlock()
	if res := pass(t, svc); res.Failed != 1 {
		t.Fatalf("pass: %+v", res)
	}
	ps, _ := svc.ListProjects(ctx, false)
	if !strings.Contains(ps[0].SyncError, "401") {
		t.Fatalf("the error is kept on the project: %q", ps[0].SyncError)
	}
	if st := svc.Statuses(); len(st) != 1 || st[0].Error == "" || st[0].LastAttempt == nil {
		t.Fatalf("status: %+v", st)
	}
	if n := len(byItem(t, app)); n != 7 {
		t.Fatalf("tickets are kept when a read fails: %d", n)
	}
}

// The stage check: a followed project's issues appear as tickets, and nothing is written to
// GitHub. This runs the real gh client against the fake gh, which logs every call.
func TestSyncWritesNothingToGitHub(t *testing.T) {
	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	dir := t.TempDir()
	t.Setenv("FAKE_GH_DIR", dir)
	project := `{"data":{"repositoryOwner":{"__typename":"Organization","projectV2":{"id":"PVT_9","title":"Board",
		"url":"https://github.com/orgs/acme/projects/9","closed":false,
		"fields":{"nodes":[{"__typename":"ProjectV2SingleSelectField","id":"F","name":"Status","options":[{"id":"1","name":"Todo"},{"id":"2","name":"Done"}]}]},
		"items":{"pageInfo":{"hasNextPage":false,"endCursor":null},"nodes":[
			{"id":"PVTI_1","type":"ISSUE","isArchived":false,
			 "fieldValues":{"nodes":[{"name":"Done","field":{"name":"Status"}}]},
			 "content":{"__typename":"Issue","id":"I_1","number":41,"title":"Ship it","body":"","url":"https://github.com/acme/widgets/issues/41",
				"state":"OPEN","stateReason":null,"updatedAt":"2026-12-01T00:00:00Z","repository":{"owner":{"login":"acme"},"name":"widgets"},
				"issueType":null,"assignees":{"nodes":[{"login":"operator"}]},"labels":{"nodes":[]},"parent":null,"blockedBy":{"nodes":[]}}},
			{"id":"PVTI_2","type":"DRAFT_ISSUE","isArchived":false,
			 "fieldValues":{"nodes":[{"name":"Todo","field":{"name":"Status"}}]},
			 "content":{"__typename":"DraftIssue","title":"Later","body":""}}]}}}}}`
	if err := os.WriteFile(filepath.Join(dir, "project.json"), []byte(project), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Settings.Patch(context.Background(), []byte(`{"github":{"projects":[{"owner":"acme","number":9}]}}`)); err != nil {
		t.Fatal(err)
	}
	svc := &ghsync.Service{Pool: app.Pool, Gh: app.GhCli, Settings: app.Settings}
	if res := pass(t, svc); res.Failed != 0 {
		t.Fatalf("pass: %+v %+v", res, svc.Statuses())
	}
	got := byItem(t, app)
	if got["PVTI_1"]["state"] != "closed" || got["PVTI_2"]["kind"] != "draft" {
		t.Fatalf("tickets: %v", got)
	}

	log, err := os.ReadFile(filepath.Join(dir, "calls.log"))
	if err != nil {
		t.Fatal(err)
	}
	calls := string(log)
	if !strings.Contains(calls, "api graphql") {
		t.Fatalf("expected a GraphQL read: %s", calls)
	}
	for _, bad := range []string{"mutation", "-X ", "--method", "issue edit", "issue close", "project item-edit"} {
		if strings.Contains(calls, bad) {
			t.Fatalf("the sync wrote to GitHub (%q): %s", bad, calls)
		}
	}
}

// Design rule R6 through the sync: an issue closed on GitHub closes its ticket through the state
// machine, recording one closed event, and a later read with the same value records nothing more.
func TestClosedOnGitHubEmitsOneClosedEvent(t *testing.T) {
	app, svc, fr := setup(t)
	ctx := context.Background()
	pass(t, svc)
	fr.edit(func(p *ghcli.Project) { p.Items[0].State = "CLOSED" })
	pass(t, svc)
	pass(t, svc)
	var closed, imported int
	if err := app.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE e.kind = 'closed'), count(*) FILTER (WHERE e.kind = 'imported')
		FROM ticket_events e JOIN tickets t ON t.id = e.ticket_id WHERE t.item_id = 'item1'`).Scan(&closed, &imported); err != nil {
		t.Fatal(err)
	}
	if closed != 1 || imported != 1 {
		t.Fatalf("events: %d closed, %d imported", closed, imported)
	}
}

func TestLabelRules(t *testing.T) {
	app, svc, _ := setup(t)
	ctx := context.Background()
	pass(t, svc)
	ps, _ := svc.ListProjects(ctx, false)
	id := ps[0].ID
	if ps[0].LabelRules == nil || len(ps[0].LabelRules) != 0 {
		t.Fatalf("a project starts with no rules, as an empty list: %+v", ps[0].LabelRules)
	}
	var fast, archived string
	if err := app.Pool.QueryRow(ctx, `SELECT id::text FROM workflows WHERE name = 'Fast Track'`).Scan(&fast); err != nil {
		t.Fatal(err)
	}
	if err := app.Pool.QueryRow(ctx, `INSERT INTO workflows (name, archived) VALUES ('Old', true) RETURNING id::text`).Scan(&archived); err != nil {
		t.Fatal(err)
	}

	rules := []ghsync.LabelRule{{Label: "  daftpunk:implement ", WorkflowID: fast}}
	p, err := svc.UpdateProject(ctx, id, ghsync.ProjectPatch{LabelRules: &rules})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.LabelRules) != 1 || p.LabelRules[0].Label != "daftpunk:implement" || p.LabelRules[0].WorkflowID != fast {
		t.Fatalf("the rule is saved, trimmed: %+v", p.LabelRules)
	}

	// Design rule R2: a patch that sends only the dispatch switch leaves the rules alone.
	on := true
	if p, err = svc.UpdateProject(ctx, id, ghsync.ProjectPatch{DispatchEnabled: &on}); err != nil || len(p.LabelRules) != 1 {
		t.Fatalf("the rules were changed by an unrelated patch: %v %+v", err, p.LabelRules)
	}

	var ie *ghsync.InputError
	for name, bad := range map[string][]ghsync.LabelRule{
		"empty label":      {{Label: " ", WorkflowID: fast}},
		"repeated label":   {{Label: "a", WorkflowID: fast}, {Label: "A", WorkflowID: fast}},
		"unknown workflow": {{Label: "a", WorkflowID: "00000000-0000-0000-0000-000000000000"}},
		"not a uuid":       {{Label: "a", WorkflowID: "implement"}},
		"archived":         {{Label: "a", WorkflowID: archived}},
	} {
		if _, err := svc.UpdateProject(ctx, id, ghsync.ProjectPatch{LabelRules: &bad}); !errors.As(err, &ie) {
			t.Fatalf("%s is refused: %v", name, err)
		}
	}
	p, _ = svc.GetProject(ctx, id)
	if len(p.LabelRules) != 1 {
		t.Fatalf("a refused patch changes nothing: %+v", p.LabelRules)
	}

	none := []ghsync.LabelRule{}
	if p, err = svc.UpdateProject(ctx, id, ghsync.ProjectPatch{LabelRules: &none}); err != nil || len(p.LabelRules) != 0 {
		t.Fatalf("an empty list removes every rule: %v %+v", err, p.LabelRules)
	}
}
