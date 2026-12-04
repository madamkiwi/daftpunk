package reports_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/reports"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

// TestRealStatusUpdate posts one status update to a real project. It writes to GitHub under the
// operator's name, so it runs only when DAFTPUNK_REAL_PROJECT_ID names a throwaway project's node
// ID (PVT_...).
func TestRealStatusUpdate(t *testing.T) {
	node := os.Getenv("DAFTPUNK_REAL_PROJECT_ID")
	if node == "" {
		t.Skip("set DAFTPUNK_REAL_PROJECT_ID=<throwaway project node ID> to run")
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
	svc := &reports.Service{Pool: app.Pool, Settings: app.Settings, GitHub: client}
	var project string
	if err := app.Pool.QueryRow(ctx, `INSERT INTO projects (github_id, owner, number, title) VALUES ($1, 'madamkiwi', 1, 'daftpunk status check')
		RETURNING id::text`, node).Scan(&project); err != nil {
		t.Fatal(err)
	}
	var ticket string
	if err := app.Pool.QueryRow(ctx, `INSERT INTO tickets (project_id, item_id, kind, title, state) VALUES ($1::uuid, 'l', 'local', 'A ticket in progress', 'executing')
		RETURNING id::text`, project).Scan(&ticket); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Pool.Exec(ctx, `INSERT INTO ticket_events (ticket_id, kind, source) VALUES ($1::uuid, 'phase_started', 'workflow')`, ticket); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Settings.Patch(ctx, []byte(`{"reports":{"postStatusUpdates":true}}`)); err != nil {
		t.Fatal(err)
	}
	r, err := svc.Post(ctx, project, "", "Throwaway status update from daftpunk's real check.")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("report: state=%s health=%s error=%q", r.State, r.Health, r.Error)
	if r.State != "posted" {
		t.Fatal("the status update was not posted")
	}
	// Retrying a posted report is refused; the marker check is what a lost answer relies on.
	recent, err := client.RecentStatusUpdates(ctx, node)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, u := range recent {
		if strings.Contains(u.Body, "daftpunk:report:"+r.ID) {
			found++
		}
	}
	t.Logf("updates on the project carrying this report's marker: %d", found)
	if found != 1 {
		t.Fatal("expected exactly one update carrying the marker")
	}
}
