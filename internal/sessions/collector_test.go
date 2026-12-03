package sessions_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/sessions"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

const sid = "11111111-2222-3333-4444-555555555555"

type env struct {
	t    *testing.T
	app  *startup.App
	dir  string // the Claude projects folder
	proj string // one project folder inside it
	cwd  string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Setenv("FAKE_GIT_REMOTE", "git@github.com:Acme/Widgets.git")
	cfg := testutil.Config(t, testutil.NewDatabase(t))
	app, err := startup.Start(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	e := &env{t: t, app: app, dir: cfg.ClaudeProjectsDir, cwd: t.TempDir()}
	e.proj = filepath.Join(e.dir, "-work-widgets")
	if err := os.MkdirAll(e.proj, 0o755); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) appendTo(path string, lines ...string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		e.t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		e.t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		if _, err := f.WriteString(l); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) pass() sessions.PassStats {
	e.t.Helper()
	st, err := e.app.Sessions.Collector.CollectOnce(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	if len(st.Errors) > 0 {
		e.t.Fatalf("pass errors: %v", st.Errors)
	}
	return st
}

func (e *env) get(id string) sessions.Detail {
	e.t.Helper()
	d, err := e.app.Sessions.Get(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

func (e *env) main() string { return filepath.Join(e.proj, sid+".jsonl") }

func meta(entrypoint, branch string) string {
	return `"sessionId":"` + sid + `","entrypoint":"` + entrypoint + `","gitBranch":"` + branch + `","version":"2.1.334"`
}

func (e *env) user(ts, text, entry, branch string) string {
	return `{"type":"user","timestamp":"` + ts + `","cwd":"` + e.cwd + `",` + meta(entry, branch) +
		`,"origin":{"kind":"human"},"message":{"role":"user","content":` + quote(text) + `}}` + "\n"
}

func assistant(ts, id string, out int, tool bool) string {
	content := `[{"type":"text","text":"assistant text that must not be stored"}]`
	if tool {
		content = `[{"type":"tool_use","name":"Bash","input":{"command":"cat secrets.txt"}}]`
	}
	return `{"type":"assistant","timestamp":"` + ts + `",` + meta("cli", "") + `,"message":{"id":"` + id +
		`","model":"claude-opus-5-5","content":` + content + `,"usage":{"input_tokens":10,"output_tokens":` + itoa(out) +
		`,"cache_read_input_tokens":1000,"cache_creation_input_tokens":200}}}` + "\n"
}

func quote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return `"` + r.Replace(s) + `"`
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestCollectorIndexesATranscript(t *testing.T) {
	e := newEnv(t)
	e.appendTo(e.main(),
		e.user("2026-12-01T10:00:00Z", "Fix https://github.com/acme/widgets/pull/7 like acme/widgets#9", "cli", "42-fix-login"),
		assistant("2026-12-01T10:00:05Z", "m1", 5, false),
		assistant("2026-12-01T10:00:06Z", "m1", 30, true), // same message, more output
		`{"type":"user","timestamp":"2026-12-01T10:00:07Z",`+meta("cli", "42-fix-login")+`,"message":{"content":[{"type":"tool_result","content":"secret output"}]}}`+"\n",
		`{"type":"user","timestamp":"2026-12-01T10:00:08Z",`+meta("cli", "42-fix-login")+`,"isMeta":true,"message":{"content":"meta line"}}`+"\n",
		e.user("2026-12-01T10:01:00Z", "<command-name>/quiz</command-name><command-args>now</command-args>", "cli", "42-fix-login"),
		`{"type":"ai-title","aiTitle":"Login fix","sessionId":"`+sid+`"}`+"\n",
		`{"type":"pr-link","sessionId":"`+sid+`","prNumber":11,"prUrl":"https://github.com/acme/widgets/pull/11","prRepository":"acme/widgets"}`+"\n",
		"not json at all\n",
	)
	st := e.pass()
	if st.Files != 1 || st.Read != 1 {
		t.Fatalf("pass: %+v", st)
	}
	d := e.get(sid)
	if d.Origin != "interactive" || d.RepoOwner != "acme" || d.RepoName != "widgets" || d.Branch != "42-fix-login" ||
		d.Model != "claude-opus-5-5" || d.Title != "Login fix" || d.Entrypoint != "cli" {
		t.Fatalf("session: %+v", d.Session)
	}
	if d.Messages != 1 || d.ToolCalls != 1 || d.Usage.Output != 30 || d.Usage.Input != 10 || d.Usage.CacheRead != 1000 {
		t.Fatalf("counters: messages=%d tools=%d usage=%+v", d.Messages, d.ToolCalls, d.Usage)
	}
	if d.Prompts != 2 || len(d.PromptList) != 2 || d.PromptList[1].Text != "/quiz now" {
		t.Fatalf("prompts: %+v", d.PromptList)
	}
	for _, p := range d.PromptList {
		if strings.Contains(p.Text, "secret") || strings.Contains(p.Text, "assistant text") {
			t.Fatalf("stored something that is not the operator's prompt: %q", p.Text)
		}
	}
	links := map[string]string{}
	for _, l := range d.Links {
		if !l.Inferred {
			t.Fatalf("collector link not marked inferred: %+v", l)
		}
		links[itoa(l.Number)] = l.Kind + "/" + l.Source
	}
	want := map[string]string{"7": "pull_request/prompt", "9": "reference/prompt", "11": "pull_request/pr_link", "42": "issue/branch"}
	for k, v := range want {
		if links[k] != v {
			t.Fatalf("links: %v, want %v", links, want)
		}
	}

	// Unchanged file: nothing read.
	if st := e.pass(); st.Read != 0 {
		t.Fatalf("an unchanged file was read again: %+v", st)
	}
	// A custom title replaces the AI title.
	e.appendTo(e.main(), `{"type":"custom-title","customTitle":"My name for it","sessionId":"`+sid+`"}`+"\n",
		`{"type":"ai-title","aiTitle":"Another AI title","sessionId":"`+sid+`"}`+"\n")
	e.pass()
	if got := e.get(sid).Title; got != "My name for it" {
		t.Fatalf("title: %q", got)
	}
}

// Lines are read once, a half-written line waits for its newline, and a message split across
// passes is counted once.
func TestCollectorReadsIncrementally(t *testing.T) {
	e := newEnv(t)
	whole := assistant("2026-12-01T10:00:06Z", "m1", 30, false)
	e.appendTo(e.main(), e.user("2026-12-01T10:00:00Z", "start", "cli", "main"),
		assistant("2026-12-01T10:00:05Z", "m1", 5, false), whole[:20])
	e.pass()
	if d := e.get(sid); d.Messages != 1 || d.Usage.Output != 5 {
		t.Fatalf("first pass: messages=%d output=%d", d.Messages, d.Usage.Output)
	}
	e.appendTo(e.main(), whole[20:], assistant("2026-12-01T10:00:09Z", "m2", 7, true))
	e.pass()
	d := e.get(sid)
	if d.Messages != 2 || d.Usage.Output != 37 || d.ToolCalls != 1 || d.Prompts != 1 {
		t.Fatalf("after second pass: messages=%d output=%d tools=%d prompts=%d", d.Messages, d.Usage.Output, d.ToolCalls, d.Prompts)
	}
	if d.StartedAt == nil || d.LastActivityAt == nil || !d.LastActivityAt.After(*d.StartedAt) {
		t.Fatalf("times: %v %v", d.StartedAt, d.LastActivityAt)
	}
}

func TestCollectorSubagentTranscripts(t *testing.T) {
	e := newEnv(t)
	e.appendTo(e.main(), e.user("2026-12-01T10:00:00Z", "use a subagent", "claude-desktop", "main"))
	sub := filepath.Join(e.proj, sid, "subagents", "agent-abc123.jsonl")
	e.appendTo(sub, e.user("2026-12-01T10:00:10Z", "Search the code for X (written by the parent agent)", "claude-desktop", "main"),
		assistant("2026-12-01T10:00:11Z", "s1", 9, true))
	e.pass()
	child := e.get(sid + ":abc123")
	if child.Origin != "subagent" || child.ParentID != sid || child.Prompts != 0 || child.ToolCalls != 1 {
		t.Fatalf("subagent: %+v", child.Session)
	}
	parent := e.get(sid)
	if parent.Subagents != 1 || len(parent.SubagentList) != 1 {
		t.Fatalf("parent does not list its subagent: %+v", parent.Session)
	}
	list, err := e.app.Sessions.List(context.Background(), sessions.Filter{})
	if err != nil || len(list) != 1 {
		t.Fatalf("subagents should be left out of the default list: %d %v", len(list), err)
	}
}

// A headless run is automation; once a daftpunk run is found for it, it is dispatched, gets an
// explicit daftpunk link, and later lines never move it back.
func TestCollectorOriginsOnlyMoveUp(t *testing.T) {
	e := newEnv(t)
	e.appendTo(e.main(), e.user("2026-12-01T10:00:00Z", "Review pull request acme/widgets#7", "sdk-cli", "main"))
	e.pass()
	if got := e.get(sid).Origin; got != "automation" {
		t.Fatalf("headless run: %s", got)
	}
	ctx := context.Background()
	var runID string
	if err := e.app.Pool.QueryRow(ctx, `INSERT INTO runs (kind, subject, status, claude_session_id)
		VALUES ('review', 'https://github.com/acme/widgets/pull/7', 'succeeded', $1) RETURNING id::text`, sid).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	e.pass()
	d := e.get(sid)
	if d.Origin != "dispatched" || d.RunID == nil || *d.RunID != runID {
		t.Fatalf("dispatched: origin=%s run=%v", d.Origin, d.RunID)
	}
	var link *sessions.Link
	for i := range d.Links {
		if d.Links[i].Number == 7 {
			link = &d.Links[i]
		}
	}
	if link == nil || link.Source != "daftpunk" || link.Inferred {
		t.Fatalf("daftpunk link should replace the inferred one: %+v", d.Links)
	}
	e.appendTo(e.main(), e.user("2026-12-01T10:05:00Z", "more", "cli", "main"))
	e.pass()
	if got := e.get(sid).Origin; got != "dispatched" {
		t.Fatalf("a dispatched session was relabelled: %s", got)
	}
}

func TestCollectorNeverLowersCounters(t *testing.T) {
	e := newEnv(t)
	e.appendTo(e.main(), e.user("2026-12-01T10:00:00Z", "one", "cli", "main"),
		assistant("2026-12-01T10:00:01Z", "m1", 50, true), assistant("2026-12-01T10:00:02Z", "m2", 50, true))
	e.pass()
	// The file is rewritten shorter.
	if err := os.WriteFile(e.main(), []byte(e.user("2026-12-01T10:00:00Z", "one", "cli", "main")), 0o644); err != nil {
		t.Fatal(err)
	}
	e.pass()
	d := e.get(sid)
	if d.Messages != 2 || d.ToolCalls != 2 || d.Usage.Output != 100 || d.Prompts != 1 {
		t.Fatalf("counters went down after a rewrite: messages=%d tools=%d output=%d prompts=%d",
			d.Messages, d.ToolCalls, d.Usage.Output, d.Prompts)
	}
}

func TestOperatorLinks(t *testing.T) {
	e := newEnv(t)
	e.appendTo(e.main(), e.user("2026-12-01T10:00:00Z", "see acme/widgets#9", "cli", "main"))
	e.pass()
	ctx := context.Background()
	d, err := e.app.Sessions.AddLink(ctx, sid, "https://github.com/acme/widgets/issues/9")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Links) != 1 || d.Links[0].Source != "operator" || d.Links[0].Inferred || d.Links[0].Kind != "issue" {
		t.Fatalf("operator link should replace the inferred one: %+v", d.Links)
	}
	// The next pass does not turn it back into an inferred link.
	e.appendTo(e.main(), e.user("2026-12-01T10:01:00Z", "again acme/widgets#9", "cli", "main"))
	e.pass()
	if l := e.get(sid).Links[0]; l.Source != "operator" || l.Inferred {
		t.Fatalf("inferred link replaced an operator link: %+v", l)
	}
	if _, err := e.app.Sessions.AddLink(ctx, sid, "acme/widgets#21"); err != nil {
		t.Fatal(err)
	}
	if list, _ := e.app.Sessions.List(ctx, sessions.Filter{Linked: "https://github.com/acme/widgets/pull/21"}); len(list) != 1 {
		t.Fatalf("linked filter: %d", len(list))
	}
	if _, err := e.app.Sessions.RemoveLink(ctx, sid, "acme/widgets#21"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.Sessions.AddLink(ctx, sid, "not a link"); err == nil {
		t.Fatal("accepted a target that is not a pull request or issue")
	}
	if _, err := e.app.Sessions.AddLink(ctx, "no-such-session", "acme/widgets#1"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("unknown session: %v", err)
	}
}
