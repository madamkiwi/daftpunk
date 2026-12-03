package harness_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/harness"
	"github.com/madamkiwi/daftpunk/internal/progress"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

// Stage 3 check: a fake claude on the path produces structured output and a progress record.
func TestClaudeRunWithFake(t *testing.T) {
	log := filepath.Join(t.TempDir(), "claude.log")
	t.Setenv("FAKE_CLAUDE_LOG", log)
	t.Setenv("ANTHROPIC_API_KEY", "sk-should-never-reach-the-child")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "also-stripped")

	gate := harness.NewGate()
	c := &harness.Claude{Bin: filepath.Join(testutil.FakeBin(), "claude"), Gate: gate}
	tracker := progress.NewTracker()
	var gotSession string
	rec := tracker.Start("run-1", func(id string) { gotSession = id })

	budget := 1.5
	res, err := c.Run(context.Background(), harness.Request{
		Cwd: t.TempDir(), Prompt: "review this", AppendSystemPrompt: "fixed rules",
		ReadOnly: true, Model: "claude-sonnet-5-5", Effort: "medium", MaxBudgetUSD: &budget,
		Tools: []string{"Read", "Grep"}, JSONSchema: json.RawMessage(`{"type":"object"}`),
		SettingSources: "project", StrictMCP: true, ExcludeDynamic: true,
	}, rec)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if string(res.Structured) != `{"ok":true,"summary":"fake"}` || res.SessionID != "fake-session-0001" || res.Turns != 2 {
		t.Fatalf("result: %+v structured=%s", res, res.Structured)
	}
	if res.Usage.CostUSD != 0.0123 || res.Usage.CacheReadTokens != 100 {
		t.Fatalf("usage: %+v", res.Usage)
	}
	if gotSession != "fake-session-0001" {
		t.Fatalf("session id not published: %q", gotSession)
	}

	snap := rec.Snapshot()
	if snap.Attached || snap.LastOutputAt == nil || snap.Quiet {
		t.Fatalf("liveness facts wrong: %+v", snap)
	}
	if snap.Work.ToolCalls != 2 || snap.Work.Messages != 2 || snap.Work.Turns != 2 {
		t.Fatalf("work: %+v", snap.Work)
	}
	for _, a := range snap.Activity {
		if strings.Contains(a.Tool, "/secret") || a.Kind == "thinking" {
			t.Fatalf("activity leaked payload: %+v", a)
		}
	}

	b, _ := os.ReadFile(log)
	l := string(b)
	for _, want := range []string{"[-p]", "[stream-json]", "[--verbose]", "[--include-partial-messages]",
		"[--permission-mode] [plan]", "[--model] [claude-sonnet-5-5]", "[--effort] [medium]",
		"[--max-budget-usd] [1.50]", "[--tools] [Read,Grep]", "[--append-system-prompt] [fixed rules]",
		"[--json-schema]", "[--setting-sources] [project]", "[--strict-mcp-config]",
		"[--exclude-dynamic-system-prompt-sections]", "ANTHROPIC_API_KEY=<unset>",
		"ANTHROPIC_AUTH_TOKEN=<unset>", "CLAUDE_CODE_ENTRYPOINT=daftpunk", "PROMPT=review this"} {
		if !strings.Contains(l, want) {
			t.Errorf("fake claude log missing %q:\n%s", want, l)
		}
	}

	// The rate_limit_event reached the gate.
	if st := gate.State(); len(st.Windows) != 2 || !st.Open {
		t.Fatalf("gate after run: %+v", st)
	}
}

func TestClaudeEditModeAndFailure(t *testing.T) {
	c := &harness.Claude{Bin: filepath.Join(testutil.FakeBin(), "claude")}
	args := c.Args(harness.Request{ReadOnly: false, SystemPrompt: "x", ExcludeDynamic: true})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--permission-mode acceptEdits") {
		t.Fatalf("edit mode: %s", joined)
	}
	if strings.Contains(joined, "exclude-dynamic") {
		t.Fatalf("exclude-dynamic must be dropped with --system-prompt: %s", joined)
	}

	stream := filepath.Join(t.TempDir(), "s.jsonl")
	_ = os.WriteFile(stream, []byte(`{"type":"system","subtype":"init","session_id":"s2"}`+"\n"), 0o644)
	t.Setenv("FAKE_CLAUDE_STREAM", stream)
	t.Setenv("FAKE_CLAUDE_EXIT", "1")
	if _, err := c.Run(context.Background(), harness.Request{Cwd: t.TempDir()}, nil); err == nil {
		t.Fatal("expected an error when claude exits without a result")
	}
}

func TestQuietIsNotFailure(t *testing.T) {
	tr := progress.NewTracker()
	now := time.Now()
	tr.Now = func() time.Time { return now }
	rec := tr.Start("r", nil)
	rec.Attached()
	rec.Output()
	now = now.Add(progress.QuietAfter + time.Second)
	s := rec.Snapshot()
	if !s.Quiet || !s.Attached {
		t.Fatalf("expected quiet and still attached: %+v", s)
	}
	for i := 0; i < 50; i++ {
		rec.ToolCall("Read")
	}
	if got := len(rec.Snapshot().Activity); got != 20 {
		t.Fatalf("activity rows kept: %d, want 20", got)
	}
}

func TestLimiterCapsAndResizes(t *testing.T) {
	l := harness.NewLimiter(2, nil)
	ctx := context.Background()
	r1, _ := l.Acquire(ctx, nil)
	r2, _ := l.Acquire(ctx, nil)

	got := make(chan struct{})
	go func() {
		r3, _ := l.Acquire(ctx, nil)
		close(got)
		r3()
	}()
	select {
	case <-got:
		t.Fatal("third run started above the limit")
	case <-time.After(100 * time.Millisecond):
	}
	l.Resize(3)
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("resize did not release the waiting run")
	}
	r1()
	r2()
	if inUse, _ := l.Stats(); inUse != 0 {
		t.Fatalf("slots leaked: %d", inUse)
	}
}

func rateLimit(util float64, resets time.Time, overage bool) json.RawMessage {
	b, _ := json.Marshal(map[string]any{
		"status": "allowed", "isUsingOverage": overage, "overageStatus": "allowed",
		"unifiedWindows": map[string]any{
			"five_hour": map[string]any{"utilization": util, "resetsAt": resets.Unix(), "status": "allowed"},
		},
	})
	return b
}

// Plan limit guard: at or above the threshold new runs wait (never fail) until the window resets.
func TestGateHoldsAtThresholdUntilReset(t *testing.T) {
	now := time.Now()
	var mu sync.Mutex
	g := harness.NewGate()
	g.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	g.PollInterval = 20 * time.Millisecond
	g.SetPolicy(80, false)

	resets := now.Add(time.Hour)
	_ = g.ObserveJSON(rateLimit(0.85, resets, false))
	st := g.State()
	if st.Open || st.ReopensAt == nil || !st.ReopensAt.Equal(resets.Truncate(time.Second)) {
		t.Fatalf("gate should be closed until reset: %+v", st)
	}

	l := harness.NewLimiter(4, g)
	held := make(chan harness.GateState, 1)
	started := make(chan struct{})
	go func() {
		rel, err := l.Acquire(context.Background(), func(s harness.GateState) { held <- s })
		if err == nil {
			close(started)
			rel()
		}
	}()
	select {
	case <-held:
	case <-time.After(time.Second):
		t.Fatal("run was not held")
	}
	select {
	case <-started:
		t.Fatal("run started while the gate was closed")
	case <-time.After(100 * time.Millisecond):
	}

	mu.Lock()
	now = resets.Add(time.Second) // the window has reset
	mu.Unlock()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("run not released after the window reset")
	}
}

func TestGateReopensOnLowerUsageOrPolicyChange(t *testing.T) {
	g := harness.NewGate()
	g.SetPolicy(80, false)
	resets := time.Now().Add(time.Hour)
	_ = g.ObserveJSON(rateLimit(0.9, resets, false))
	if g.State().Open {
		t.Fatal("should be closed at 90%")
	}
	g.SetPolicy(95, false)
	if !g.State().Open {
		t.Fatal("raising the threshold should reopen")
	}
	g.SetPolicy(80, false)
	_ = g.ObserveJSON(rateLimit(0.5, resets, false))
	if !g.State().Open {
		t.Fatal("a newer, lower reading should reopen")
	}
	g.SetPolicy(0, false)
	_ = g.ObserveJSON(rateLimit(0.99, resets, false))
	if !g.State().Open {
		t.Fatal("threshold 0 disables the utilization check")
	}
}

func TestGateHoldsOnOverage(t *testing.T) {
	g := harness.NewGate()
	g.SetPolicy(80, false)
	_ = g.ObserveJSON(rateLimit(0.3, time.Now().Add(time.Hour), true))
	st := g.State()
	if st.Open || !st.UsingOverage || !strings.Contains(st.Reason, "overage") {
		t.Fatalf("overage should close the gate: %+v", st)
	}
	g.SetPolicy(80, true)
	if !g.State().Open {
		t.Fatal("allowing overage should reopen")
	}
}

// The fake stream drives the same guard end to end.
func TestFakeStreamClosesGate(t *testing.T) {
	g := harness.NewGate()
	g.SetPolicy(80, false)
	c := &harness.Claude{Bin: filepath.Join(testutil.FakeBin(), "claude"), Gate: g}
	t.Setenv("FAKE_CLAUDE_UTIL", "0.85")
	if _, err := c.Run(context.Background(), harness.Request{Cwd: t.TempDir()}, nil); err != nil {
		t.Fatal(err)
	}
	if g.State().Open {
		t.Fatal("0.85 utilization from the stream should close the gate")
	}
	t.Setenv("FAKE_CLAUDE_UTIL", "0.2")
	t.Setenv("FAKE_CLAUDE_OVERAGE", "true")
	if _, err := c.Run(context.Background(), harness.Request{Cwd: t.TempDir()}, nil); err != nil {
		t.Fatal(err)
	}
	if st := g.State(); st.Open || !st.UsingOverage {
		t.Fatalf("overage from the stream should close the gate: %+v", st)
	}
}
