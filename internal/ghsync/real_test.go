package ghsync_test

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/ghsync"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

// TestRealFiling files one ticket as a real issue and adds it to a real project. It writes to
// GitHub under the operator's name, so it runs only when DAFTPUNK_REAL_PROJECT names a throwaway
// project as owner/number and DAFTPUNK_REAL_REPO names the repository to file in.
func TestRealFiling(t *testing.T) {
	project, repo := os.Getenv("DAFTPUNK_REAL_PROJECT"), os.Getenv("DAFTPUNK_REAL_REPO")
	if project == "" || repo == "" {
		t.Skip("set DAFTPUNK_REAL_PROJECT=owner/number and DAFTPUNK_REAL_REPO=owner/name to run")
	}
	owner, numText, _ := strings.Cut(project, "/")
	if _, err := strconv.Atoi(numText); err != nil {
		t.Fatalf("DAFTPUNK_REAL_PROJECT must be owner/number: %v", err)
	}
	gh, err := exec.LookPath("gh")
	if err != nil || strings.Contains(gh, "fakebin") {
		t.Skip("run without the fake programs on PATH, so the real gh is used")
	}
	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	ctx := context.Background()
	client := &ghcli.Client{Bin: gh}
	svc := &ghsync.Service{Pool: app.Pool, Gh: client, Out: client, Settings: app.Settings}
	if _, err := app.Settings.Patch(ctx, []byte(`{"github":{"projects":[{"owner":"`+owner+`","number":`+numText+`}],"fileIssues":true}}`)); err != nil {
		t.Fatal(err)
	}
	if res, err := svc.RunOnce(ctx); err != nil || res.Failed != 0 {
		t.Fatalf("read the project: %+v %v %+v", res, err, svc.Statuses())
	}
	ps, _ := svc.ListProjects(ctx, false)
	id, err := svc.CreateTicket(ctx, ghsync.NewTicket{ProjectID: ps[0].ID, Repo: repo, Title: "daftpunk filing check (throwaway)",
		Objective: "Check that daftpunk files a ticket as an issue and adds it to the project.", Context: "Outbound sync",
		Before: "The ticket exists only in daftpunk.", After: "The ticket is an issue on the throwaway project.",
		SuccessCriteria: "One issue, on the project, with this four-part body."})
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.RunOnce(ctx)
	t.Logf("filing pass: %+v %v", res, err)
	if d, _ := svc.GetTicket(ctx, id); d.FileState == "unknown" {
		// The operator's retry: the issue already filed is found by its marker, not filed again.
		t.Logf("filing was unknown (%s); retrying as the operator would", d.FileError)
		if err := svc.RetryFiling(ctx, id); err != nil {
			t.Fatal(err)
		}
		res, err = svc.RunOnce(ctx)
		t.Logf("retry pass: %+v %v", res, err)
	}
	d, err := svc.GetTicket(ctx, id)
	if err != nil || d.FileState != "filed" || d.IssueNumber == nil {
		t.Fatalf("not filed: %+v %v", d.Ticket, err)
	}
	// Read back until GitHub's listing shows the new item, which can lag.
	for i := 0; i < 12; i++ {
		res, err = svc.RunOnce(ctx)
		var n int
		_ = app.Pool.QueryRow(ctx, `SELECT count(*) FROM tickets WHERE issue_number = $1 AND fingerprint <> ''`, *d.IssueNumber).Scan(&n)
		t.Logf("read-back pass %d: %+v %v (copied %d)", i+1, res, err, n)
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Second)
	}
	var copies int
	var same bool
	if err := app.Pool.QueryRow(ctx, `SELECT count(*), bool_and(id::text = $2) FROM tickets WHERE issue_number = $1 AND repo_name = $3`,
		*d.IssueNumber, id, strings.SplitN(repo, "/", 2)[1]).Scan(&copies, &same); err != nil {
		t.Fatal(err)
	}
	t.Logf("ticket for issue #%d: %s, copies=%d same=%v", *d.IssueNumber, d.URL, copies, same)
	if copies != 1 || !same {
		t.Fatal("the filed issue should be read back as the same, single ticket")
	}
}
