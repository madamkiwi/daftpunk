package runs_test

import (
	"context"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/harness"
	"github.com/madamkiwi/daftpunk/internal/roles"
	"github.com/madamkiwi/daftpunk/internal/runs"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

func TestExecuteRecordsRunAndRecovers(t *testing.T) {
	dbURL := testutil.NewDatabase(t)
	app, err := startup.Start(context.Background(), testutil.Config(t, dbURL), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cur := app.Settings.Get()
	w, err := app.Workers.Resolve(ctx, cur, roles.CodeReviewer, "")
	if err != nil {
		t.Fatal(err)
	}
	sys, _ := app.Prompts.Compose(ctx, roles.CodeReviewer, w.Instructions)
	req := runs.ApplyWorker(harness.Request{Cwd: t.TempDir(), Prompt: "hi", AppendSystemPrompt: sys, ReadOnly: true}, w, cur.Harness)
	if req.Model != w.Model || req.SettingSources != "project" || !req.StrictMCP || !req.ExcludeDynamic {
		t.Fatalf("worker and harness settings not applied: %+v", req)
	}

	id, res, err := app.Runs.Execute(ctx, runs.Spec{Kind: "test", Subject: "x", Role: roles.CodeReviewer, Worker: w, Request: req})
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID == "" {
		t.Fatal("no session id")
	}
	r, err := app.Runs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "succeeded" || r.ClaudeSessionID != "fake-session-0001" || r.CostUSD != 0.0123 ||
		r.Usage.OutputTokens != 12 || r.Turns != 2 || r.WorkerID == nil || r.Progress != nil {
		t.Fatalf("stored run: %+v", r)
	}

	// A run left live by a crash is marked interrupted at the next startup.
	if _, err := app.Pool.Exec(ctx, "INSERT INTO runs (kind, status, started_at) VALUES ('test', 'running', now())"); err != nil {
		t.Fatal(err)
	}
	app.Close()
	app2, err := startup.Start(ctx, testutil.Config(t, dbURL), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app2.Close()
	var n int
	_ = app2.Pool.QueryRow(ctx, "SELECT count(*) FROM runs WHERE status = 'interrupted'").Scan(&n)
	if n != 1 {
		t.Fatalf("interrupted runs: %d", n)
	}
}

// A run held by the plan limit guard shows as waiting_plan_limit, and cancelling it while it
// waits records it as cancelled rather than failed.
func TestRunWaitsOnPlanLimit(t *testing.T) {
	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	app.Gate.SetPolicy(80, false)
	_ = app.Gate.ObserveJSON([]byte(`{"status":"allowed","unifiedWindows":{"five_hour":{"utilization":0.95,"resetsAt":` +
		itoa(time.Now().Add(time.Hour).Unix()) + `}}}`))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan string, 1)
	go func() {
		id, _, _ := app.Runs.Execute(ctx, runs.Spec{Kind: "test", Request: harness.Request{Cwd: t.TempDir()}})
		done <- id
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var st string
		_ = app.Pool.QueryRow(context.Background(), "SELECT status FROM runs ORDER BY created_at DESC LIMIT 1").Scan(&st)
		if st == "waiting_plan_limit" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run never showed waiting_plan_limit, last status %q", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	id := <-done
	r, _ := app.Runs.Get(context.Background(), id)
	if r.Status != "cancelled" {
		t.Fatalf("status after cancel: %s", r.Status)
	}
}

func itoa(n int64) string {
	b := []byte{}
	if n == 0 {
		return "0"
	}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
