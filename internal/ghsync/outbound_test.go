package ghsync_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/ghsync"
)

// fakeWriter files issues in memory. With createUnknown or addUnknown set, the write happens but
// the answer is lost, as when a connection drops after GitHub acted.
type fakeWriter struct {
	mu            sync.Mutex
	issues        []ghcli.Issue
	items         map[string]string // issue node ID to project item ID
	creates, adds int
	createErr     error
	createUnknown bool
	addUnknown    bool
	comments      []string
	closed        []int
	readErr       error
	closeErr      error
	private       bool
	commentErr    error
	labelOps      []string // "add label", "remove label" and "create label"
	labelErr      error
}

func (f *fakeWriter) Login(context.Context) (string, error) { return "operator", nil }

func (f *fakeWriter) CreateIssue(_ context.Context, _, _, title, body string) (*ghcli.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	if f.createErr != nil {
		return nil, f.createErr
	}
	n := 100 + len(f.issues)
	is := ghcli.Issue{Number: n, NodeID: "I_" + itoa(n), HTMLURL: "https://github.com/acme/widgets/issues/" + itoa(n), Body: body, State: "open"}
	f.issues = append(f.issues, is)
	if f.createUnknown {
		f.createUnknown = false
		return nil, errors.New("connection reset by peer")
	}
	return &is, nil
}

func (f *fakeWriter) FindIssueByMarker(_ context.Context, _, _, _, marker string) (*ghcli.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, is := range f.issues {
		if strings.Contains(is.Body, marker) {
			cp := is
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *fakeWriter) AddToProject(_ context.Context, _, content string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adds++
	if f.items == nil {
		f.items = map[string]string{}
	}
	if _, ok := f.items[content]; !ok {
		f.items[content] = "PVTI_" + content
	}
	if f.addUnknown {
		f.addUnknown = false
		return "", errors.New("connection reset by peer")
	}
	return f.items[content], nil
}

func outboundSetup(t *testing.T, fileIssues bool) (*ghsync.Service, *fakeWriter, *fakeReader, string) {
	t.Helper()
	app, svc, fr := setup(t)
	fw := &fakeWriter{}
	svc.Out = fw
	pass(t, svc)
	if fileIssues {
		if _, err := app.Settings.Patch(context.Background(), []byte(`{"github":{"fileIssues":true}}`)); err != nil {
			t.Fatal(err)
		}
	}
	ps, _ := svc.ListProjects(context.Background(), false)
	return svc, fw, fr, ps[0].ID
}

func newTicket(t *testing.T, svc *ghsync.Service, project string) string {
	t.Helper()
	id, err := svc.CreateTicket(context.Background(), ghsync.NewTicket{ProjectID: project, Title: "Add rate limits",
		Objective: "Limit requests per user", Context: "The API gateway", Before: "No limit", After: "100 requests a minute",
		SuccessCriteria: "Requests over the limit get 429", Priority: "P1"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func ticketRow(t *testing.T, svc *ghsync.Service, id string) ghsync.TicketDetail {
	t.Helper()
	d, err := svc.GetTicket(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Item adds the filed issue to the fake project, as GitHub would show it on the next read.
func addFiledItem(fr *fakeReader, fw *fakeWriter) {
	fw.mu.Lock()
	is := fw.issues[0]
	fw.mu.Unlock()
	fr.edit(func(p *ghcli.Project) {
		p.Items = append(p.Items, ghcli.ProjectItem{ID: "PVTI_" + is.NodeID, Type: "ISSUE", IssueID: is.NodeID, Owner: "acme",
			Repo: "widgets", Number: is.Number, URL: is.HTMLURL, Title: "Add rate limits", Body: is.Body, State: "OPEN",
			Fields: map[string]string{"Status": "Todo"}})
	})
}

func TestNewTicketWaitsForTheFilingSwitch(t *testing.T) {
	svc, fw, _, project := outboundSetup(t, false)
	id := newTicket(t, svc, project)
	pass(t, svc)
	d := ticketRow(t, svc, id)
	if d.Kind != "local" || d.FileState != "pending" || d.Removed || d.RepoName != "widgets" {
		t.Fatalf("a new ticket waits, on the primary repository: %+v", d.Ticket)
	}
	if fw.creates != 0 || fw.adds != 0 {
		t.Fatal("nothing is written while filing is off")
	}
	if _, err := svc.CreateTicket(context.Background(), ghsync.NewTicket{ProjectID: project}); err == nil {
		t.Fatal("a ticket needs a title")
	}
	if _, err := svc.CreateTicket(context.Background(), ghsync.NewTicket{ProjectID: project, Title: "x", Repo: "nope"}); err == nil {
		t.Fatal("a bad repository is refused")
	}
}

func TestFilingCreatesTheIssueAndAddsItToTheProject(t *testing.T) {
	svc, fw, fr, project := outboundSetup(t, true)
	id := newTicket(t, svc, project)
	if res := pass(t, svc); res.Filed != 1 {
		t.Fatalf("pass: %+v", res)
	}
	d := ticketRow(t, svc, id)
	if d.Kind != "issue" || d.FileState != "filed" || d.IssueNumber == nil || *d.IssueNumber != 100 {
		t.Fatalf("the ticket became the issue: %+v", d.Ticket)
	}
	body := fw.issues[0].Body
	for _, want := range []string{"## Abstract\n\nLimit requests per user", "## Components\n\nThe API gateway", "## Before\n\nNo limit",
		"## After\n\n100 requests a minute", "### Success criteria", "<!-- daftpunk:ticket:" + id + " -->"} {
		if !strings.Contains(body, want) {
			t.Errorf("the issue body lacks %q:\n%s", want, body)
		}
	}

	// GitHub's listing can lag: a read that does not show the new item yet leaves it alone.
	pass(t, svc)
	if d := ticketRow(t, svc, id); d.Removed {
		t.Fatal("a just-filed ticket was marked removed because the listing lagged")
	}

	// The next read sees the item and keeps the same ticket: no duplicate, no state change.
	addFiledItem(fr, fw)
	pass(t, svc)
	list, _ := svc.ListTickets(context.Background(), ghsync.TicketFilter{Query: "rate limits"})
	if len(list) != 1 || list[0].ID != id || list[0].State != "draft" {
		t.Fatalf("one ticket for the filed issue: %+v", list)
	}
	if fw.creates != 1 || fw.adds != 1 {
		t.Fatalf("filed once: %d creates, %d adds", fw.creates, fw.adds)
	}
}

// Design rule R9: a write whose outcome is unknown is not repeated automatically, and a retry
// finds what was already done instead of doing it again.
func TestFilingAfterAnUnknownOutcome(t *testing.T) {
	svc, fw, fr, project := outboundSetup(t, true)
	fw.createUnknown = true
	id := newTicket(t, svc, project)
	pass(t, svc)
	if d := ticketRow(t, svc, id); d.FileState != "unknown" || !strings.Contains(d.FileError, "unknown outcome") {
		t.Fatalf("an unknown outcome is recorded: %+v", d.Ticket)
	}
	pass(t, svc)
	if fw.creates != 1 {
		t.Fatalf("an unknown write was repeated: %d", fw.creates)
	}

	if err := svc.RetryFiling(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	fw.addUnknown = true
	pass(t, svc)
	if fw.creates != 1 {
		t.Fatalf("the retry filed a second issue: %d", fw.creates)
	}
	if d := ticketRow(t, svc, id); d.FileState != "unknown" || !strings.Contains(d.FileError, "#100 was filed") {
		t.Fatalf("the project add is the unknown step now: %+v", d.Ticket)
	}

	// Meanwhile the issue did reach the project, and a read copied it into its own row.
	addFiledItem(fr, fw)
	pass(t, svc)
	if err := svc.RetryFiling(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	pass(t, svc)
	list, _ := svc.ListTickets(context.Background(), ghsync.TicketFilter{Query: "rate limits"})
	if len(list) != 1 || list[0].ID != id || list[0].Kind != "issue" {
		t.Fatalf("the copy is folded into the original ticket: %+v", list)
	}
}

func TestRefusedFilingIsNotRetried(t *testing.T) {
	svc, fw, _, project := outboundSetup(t, true)
	fw.createErr = &ghcli.Error{Status: 410, Stderr: "Issues are disabled for this repo (HTTP 410)", Err: errors.New("exit status 1")}
	id := newTicket(t, svc, project)
	pass(t, svc)
	pass(t, svc)
	d := ticketRow(t, svc, id)
	if d.FileState != "rejected" || !strings.Contains(d.FileError, "refused") || fw.creates != 1 {
		t.Fatalf("a refusal is recorded once: %+v creates=%d", d.Ticket, fw.creates)
	}
	if err := svc.RetryFiling(context.Background(), newTicket(t, svc, project)); err == nil {
		t.Fatal("only a refused or unknown filing can be retried")
	}
}
