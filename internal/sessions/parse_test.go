package sessions

import (
	"strings"
	"testing"
)

func TestFindRefs(t *testing.T) {
	refs := FindRefs(`Fix https://github.com/acme/widgets/pull/7 and see acme/widgets#9,
also https://github.com/acme/gadgets/issues/3 (and acme/widgets#9 again); not a#b or path/to/file#12x,
nor placeholders like owner/repo#123 or https://github.com/OWNER/REPO/pull/1`)
	want := []string{"acme/widgets#7 pull_request", "acme/gadgets#3 issue", "acme/widgets#9 reference"}
	var got []string
	for _, r := range refs {
		got = append(got, r.Owner+"/"+r.Repo+"#"+itoa(r.Number)+" "+r.Kind)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("refs: %v", got)
	}
}

func TestBranchIssue(t *testing.T) {
	cases := map[string]int{"42-fix-login": 42, "lily/123-fix": 123, "77": 77, "issue_5": 0, "main": 0,
		"2026-11-30-notes": 0, "claude/2026-11-30-x": 0, "feature/x-12": 0}
	for branch, want := range cases {
		n, ok := BranchIssue(branch)
		if (want == 0 && ok) || (want != 0 && n != want) {
			t.Errorf("%s: got %d %v, want %d", branch, n, ok, want)
		}
	}
}

func TestPromptText(t *testing.T) {
	cases := []struct {
		content string
		want    string
		ok      bool
	}{
		{`"Please fix the login bug"`, "Please fix the login bug", true},
		{`[{"type":"text","text":"look at this"},{"type":"image"}]`, "look at this", true},
		{`[{"type":"tool_result","content":"secret output"}]`, "", false},
		{`"<command-message>quiz</command-message>\n<command-name>/quiz</command-name>\n<command-args>--on-plan x.md</command-args>"`, "/quiz --on-plan x.md", true},
		{`"<local-command-stdout>done</local-command-stdout>"`, "", false},
		{`"<system-reminder>internal</system-reminder>"`, "", false},
		{`"   "`, "", false},
	}
	for _, c := range cases {
		got, ok := promptText([]byte(c.content))
		if got != c.want || ok != c.ok {
			t.Errorf("%s: got %q %v", c.content, got, ok)
		}
	}
}

// One assistant message is written as several lines sharing an ID; it counts once, and only
// usage growth is added, even when the lines arrive in different passes.
func TestAssistantMessageCountedOnce(t *testing.T) {
	a1 := `{"type":"assistant","timestamp":"2026-12-01T10:00:00Z","message":{"id":"m1","model":"claude-sonnet-5-5","content":[{"type":"text","text":"hidden"}],"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":100,"cache_creation_input_tokens":50}}}`
	a2 := `{"type":"assistant","timestamp":"2026-12-01T10:00:01Z","message":{"id":"m1","model":"claude-sonnet-5-5","content":[{"type":"tool_use","name":"Read","input":{"file_path":"/secret"}}],"usage":{"input_tokens":10,"output_tokens":40,"cache_read_input_tokens":100,"cache_creation_input_tokens":50}}}`
	a3 := `{"type":"assistant","timestamp":"2026-12-01T10:00:02Z","message":{"id":"m2","model":"<synthetic>","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`
	var cur cursor
	first := parse([]byte(a1+"\n"), &cur, false)
	second := parse([]byte(a2+"\n"+a3+"\n"), &cur, false)
	if first.Messages+second.Messages != 2 || second.ToolCalls != 1 {
		t.Fatalf("messages=%d tools=%d", first.Messages+second.Messages, second.ToolCalls)
	}
	total := first.Usage.plus(second.Usage)
	if total != (Usage{Input: 11, Output: 41, CacheRead: 100, CacheWrite: 50}) {
		t.Fatalf("usage counted wrong: %+v", total)
	}
	// The second chunk ends with a synthetic message, which must not replace the real model.
	if first.Model != "claude-sonnet-5-5" || second.Model != "claude-sonnet-5-5" {
		t.Fatalf("model: %q %q (synthetic models are ignored)", first.Model, second.Model)
	}
}
