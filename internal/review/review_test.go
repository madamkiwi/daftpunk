package review_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/review"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

const prURL = "https://github.com/acme/widgets/pull/7"

const diff = `diff --git a/app/main.go b/app/main.go
index 111..222 100644
--- a/app/main.go
+++ b/app/main.go
@@ -1,3 +1,4 @@
 package main
+import "os"
 func main() {
 }
`

type env struct {
	t     *testing.T
	app   *startup.App
	ghDir string
	cfgDB string
}

func prJSON(sha string, state string, draft bool, author string) string {
	b, _ := json.Marshal(map[string]any{
		"number": 7, "title": "Add the thing", "state": state, "isDraft": draft, "headRefOid": sha,
		"headRefName": "feat", "baseRefName": "main", "url": prURL, "author": map[string]string{"login": author},
	})
	return string(b)
}

// findingsStream is a fake Claude Code stream whose structured output is the given findings.
func findingsStream(t *testing.T, findings ...map[string]any) string {
	out, _ := json.Marshal(map[string]any{"summary": "Mostly fine; one real bug.", "findings": findings})
	res, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "num_turns": 3,
		"result": string(out), "structured_output": json.RawMessage(out), "session_id": "s-review",
		"usage": map[string]int{"input_tokens": 10, "output_tokens": 20}})
	p := filepath.Join(t.TempDir(), "stream.jsonl")
	body := `{"type":"system","subtype":"init","session_id":"s-review"}` + "\n" + string(res) + "\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

var standardFindings = []map[string]any{
	{"severity": "P1", "title": "os imported but unused", "path": "app/main.go", "line": 2, "body": "This will not compile."},
	{"severity": "P2", "title": "Missing test", "path": "app/other.go", "line": 10, "body": "Worth a test."},
	{"severity": "P3", "title": "Typo in comment", "path": "app/main.go", "line": 99, "body": "Minor."},
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ghDir := t.TempDir()
	t.Setenv("FAKE_GH_DIR", ghDir)
	t.Setenv("FAKE_GH_LOGIN", "operator")
	t.Setenv("FAKE_CLAUDE_STREAM", findingsStream(t, standardFindings...))
	write(t, filepath.Join(ghDir, "pr.json"), prJSON("aaaa111", "OPEN", false, "someone"))
	write(t, filepath.Join(ghDir, "diff.patch"), diff)

	dbURL := testutil.NewDatabase(t)
	app, err := startup.Start(context.Background(), testutil.Config(t, dbURL), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	app.Reviews.RetryDelays = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}
	return &env{t: t, app: app, ghDir: ghDir, cfgDB: dbURL}
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e *env) setPublish(on bool) {
	e.t.Helper()
	b, _ := json.Marshal(map[string]any{"review": map[string]any{"publish": on}})
	if _, err := e.app.Settings.Patch(context.Background(), b); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) patch(doc string) {
	e.t.Helper()
	if _, err := e.app.Settings.Patch(context.Background(), []byte(doc)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) enqueue(dryRun bool) review.Review {
	e.t.Helper()
	rs, err := e.app.Reviews.Enqueue(context.Background(), []string{prURL}, dryRun)
	if err != nil {
		e.t.Fatal(err)
	}
	return rs[0]
}

func (e *env) processOne() {
	e.t.Helper()
	ok, err := e.app.Reviews.ProcessNext(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	if !ok {
		e.t.Fatal("expected a review to be claimed")
	}
}

func (e *env) get(id string) review.Review {
	e.t.Helper()
	r, err := e.app.Reviews.Get(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) calls() string {
	b, _ := os.ReadFile(filepath.Join(e.ghDir, "calls.log"))
	return string(b)
}

func (e *env) posts() int { return strings.Count(e.calls(), "api -X POST") }

func (e *env) posted(n int) map[string]any {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.ghDir, "posted-"+strconv.Itoa(n)+".json"))
	if err != nil {
		e.t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

// Stage 4 check, first half: a pasted link produces stored findings and posts nothing.
func TestDryRunStoresFindingsAndPostsNothing(t *testing.T) {
	e := newEnv(t)

	// Publishing off globally: even a request marked dryRun=false posts nothing.
	r := e.enqueue(false)
	e.processOne()
	got := e.get(r.ID)
	if got.Status != "succeeded" || got.PublishState != "withheld" || got.RecommendedVerdict != "REQUEST_CHANGES" {
		t.Fatalf("review: status=%s publish=%s verdict=%s err=%s", got.Status, got.PublishState, got.RecommendedVerdict, got.Error)
	}
	if len(got.Findings) != 3 {
		t.Fatalf("findings stored: %d", len(got.Findings))
	}
	for _, f := range got.Findings {
		if f.Disposition != "withheld" || f.Posted {
			t.Fatalf("finding should be withheld: %+v", f)
		}
	}
	if got.HeadSHA != "aaaa111" || got.PRTitle != "Add the thing" || got.RunID == nil || got.WorkerID == nil {
		t.Fatalf("pull request facts or run link missing: %+v", got)
	}
	if e.posts() != 0 {
		t.Fatalf("dry run posted to GitHub:\n%s", e.calls())
	}
	// The discussion was fetched in full before the reviewer ran.
	for _, want := range []string{"pulls/7/reviews", "issues/7/comments", "pulls/7/comments", "api graphql"} {
		if !strings.Contains(e.calls(), want) {
			t.Errorf("discussion fetch missing %q", want)
		}
	}
	// Inputs live outside the checkout; the worktree and its ownership file are gone.
	disc, err := os.ReadFile(filepath.Join(e.app.Cfg.DataDir, "reviews", r.ID, "discussion.json"))
	if err != nil || !strings.Contains(string(disc), `"resolved": true`) {
		t.Fatalf("discussion snapshot: %v %s", err, disc)
	}
	left, _ := filepath.Glob(filepath.Join(e.app.Cfg.CodeRoot, "widgets-worktrees", "*"))
	if len(left) != 0 {
		t.Fatalf("worktree not cleaned: %v", left)
	}

	// Publishing on, but the request is a dry run: still nothing.
	e.setPublish(true)
	r2 := e.enqueue(true)
	e.processOne()
	if got := e.get(r2.ID); got.PublishState != "withheld" || e.posts() != 0 {
		t.Fatalf("dry run request posted: %s, posts=%d", got.PublishState, e.posts())
	}
}

// Stage 4 check, second half: switching publish on posts exactly one review.
func TestPublishPostsExactlyOneReview(t *testing.T) {
	e := newEnv(t)
	e.setPublish(true)
	r := e.enqueue(false)
	e.processOne()

	got := e.get(r.ID)
	if got.Status != "succeeded" || got.PublishState != "published" {
		t.Fatalf("status=%s publish=%s err=%s", got.Status, got.PublishState, got.Error)
	}
	if e.posts() != 1 || !strings.Contains(e.calls(), "repos/acme/widgets/pulls/7/reviews") {
		t.Fatalf("expected exactly one review post:\n%s", e.calls())
	}
	p := e.posted(1)
	if p["event"] != "REQUEST_CHANGES" || p["commit_id"] != "aaaa111" {
		t.Fatalf("payload: %v", p)
	}
	comments, _ := p["comments"].([]any)
	if len(comments) != 1 || comments[0].(map[string]any)["line"].(float64) != 2 {
		t.Fatalf("inline comments: %v", comments)
	}
	body := p["body"].(string)
	if !strings.Contains(body, "Missing test") || !strings.Contains(body, "Typo in comment") ||
		strings.Contains(body, "os imported") || strings.Contains(strings.ToLower(body), "daftpunk") {
		t.Fatalf("body: %q", body)
	}
	// What GitHub confirmed is recorded separately from the recommendation.
	if got.RecommendedVerdict != "REQUEST_CHANGES" || got.Published.State != "CHANGES_REQUESTED" ||
		got.Published.ID == nil || *got.Published.ID != 1001 || got.Published.Commit != "aaaa111" {
		t.Fatalf("published record: %+v verdict=%s", got.Published, got.RecommendedVerdict)
	}
	disp := map[string]string{}
	for _, f := range got.Findings {
		disp[f.Title] = f.Disposition
		if !f.Posted {
			t.Fatalf("finding not marked posted: %+v", f)
		}
	}
	if disp["os imported but unused"] != "inline" || disp["Missing test"] != "body" {
		t.Fatalf("dispositions: %v", disp)
	}

	// A re-review never posts the same findings again.
	r2, err := e.app.Reviews.Rerun(context.Background(), r.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	e.processOne()
	got2 := e.get(r2.ID)
	if got2.PublishState != "published" || e.posts() != 2 {
		t.Fatalf("re-review: %s posts=%d", got2.PublishState, e.posts())
	}
	p2 := e.posted(2)
	if c, _ := p2["comments"].([]any); len(c) != 0 || strings.Contains(p2["body"].(string), "Missing test") {
		t.Fatalf("re-review reposted findings: %v", p2)
	}
	for _, f := range got2.Findings {
		if f.Disposition != "duplicate" || f.Posted {
			t.Fatalf("re-review finding: %+v", f)
		}
	}
}

func TestOwnPullRequestGetsPlainComment(t *testing.T) {
	e := newEnv(t)
	t.Setenv("FAKE_GH_LOGIN", "someone") // the pull request's author
	e.setPublish(true)
	r := e.enqueue(false)
	e.processOne()
	got := e.get(r.ID)
	if got.Published.Kind != "comment" || got.PublishState != "published" {
		t.Fatalf("own pull request: %+v %s %s", got.Published, got.PublishState, got.Error)
	}
	if strings.Contains(e.calls(), "pulls/7/reviews --input") || !strings.Contains(e.calls(), "issues/7/comments --input") {
		t.Fatalf("expected a comment, not a review:\n%s", e.calls())
	}
	if !strings.Contains(e.posted(1)["body"].(string), "os imported but unused") {
		t.Fatalf("comment body: %v", e.posted(1))
	}
}

// A failed discussion fetch fails the attempt: the reviewer never runs, and the retry
// deadline is stored so it survives a restart.
func TestDiscussionFailureFailsAttemptAndSchedulesRetry(t *testing.T) {
	e := newEnv(t)
	t.Setenv("FAKE_GH_FAIL_DISCUSSION", "1")
	r := e.enqueue(true)
	e.processOne()
	got := e.get(r.ID)
	if got.Status != "queued" || got.Attempts != 1 || !strings.Contains(got.Error, "discussion") {
		t.Fatalf("after failure: %+v", got)
	}
	if got.NextAttemptAt == nil || time.Until(*got.NextAttemptAt) < 25*time.Second {
		t.Fatalf("retry deadline: %v", got.NextAttemptAt)
	}
	if got.RunID != nil {
		t.Fatal("reviewer ran without the discussion")
	}
	if ok, _ := e.app.Reviews.ProcessNext(context.Background()); ok {
		t.Fatal("retried before its deadline")
	}

	// After the third retry fails, the review fails for good.
	e.app.Reviews.RetryDelays = []time.Duration{0, 0, 0}
	_, _ = e.app.Pool.Exec(context.Background(), "UPDATE reviews SET next_attempt_at = now() WHERE id = $1", r.ID)
	for i := 0; i < 3; i++ {
		e.processOne()
	}
	if got := e.get(r.ID); got.Status != "failed" || got.Attempts != 4 {
		t.Fatalf("after retries: status=%s attempts=%d", got.Status, got.Attempts)
	}
}

func TestUnknownSubmissionOutcomeIsNeverRetried(t *testing.T) {
	e := newEnv(t)
	t.Setenv("FAKE_GH_POST", "unknown")
	e.setPublish(true)
	r := e.enqueue(false)
	e.processOne()
	got := e.get(r.ID)
	if got.Status != "needs_attention" || got.PublishState != "unknown" || got.NextAttemptAt != nil {
		t.Fatalf("unknown outcome: %+v", got)
	}
	if ok, _ := e.app.Reviews.ProcessNext(context.Background()); ok || e.posts() != 1 {
		t.Fatalf("an unknown submission was repeated: posts=%d", e.posts())
	}
}

// A rejected submission is not retried: a retry would rerun the whole review only to be refused
// again (design rule R1). The review waits for the operator, who can rerun it.
func TestRejectedSubmissionWaitsForOperator(t *testing.T) {
	e := newEnv(t)
	t.Setenv("FAKE_GH_POST", "422")
	e.setPublish(true)
	r := e.enqueue(false)
	e.processOne()
	got := e.get(r.ID)
	if got.Status != "needs_attention" || got.PublishState != "rejected" || got.NextAttemptAt != nil {
		t.Fatalf("rejected: status=%s publish=%s next=%v", got.Status, got.PublishState, got.NextAttemptAt)
	}
	if len(got.Findings) == 0 {
		t.Fatal("findings were dropped after a rejection")
	}
	if ok, _ := e.app.Reviews.ProcessNext(context.Background()); ok {
		t.Fatal("a rejected review was run again automatically")
	}
}

func TestHeadMovedDuringReview(t *testing.T) {
	e := newEnv(t)
	e.setPublish(true)
	// First pr view sees aaaa111; the re-check before posting sees bbbb222.
	write(t, filepath.Join(e.ghDir, "pr.2.json"), prJSON("bbbb222", "OPEN", false, "someone"))
	r := e.enqueue(false)
	e.processOne()
	got := e.get(r.ID)
	if got.Status != "queued" || !strings.Contains(got.Error, "head moved") || e.posts() != 0 || got.Attempts != 0 {
		t.Fatalf("head moved without pin: %+v posts=%d", got, e.posts())
	}

	// With the pin setting, it posts against the commit that was reviewed.
	e.patch(`{"review":{"pinReviewedCommit":true}}`)
	_ = os.Remove(filepath.Join(e.ghDir, ".count-prview"))
	write(t, filepath.Join(e.ghDir, "pr.1.json"), prJSON("aaaa111", "OPEN", false, "someone"))
	e.processOne()
	if got := e.get(r.ID); got.PublishState != "published" || e.posted(1)["commit_id"] != "aaaa111" {
		t.Fatalf("pinned post: %s %v", got.PublishState, e.posted(1))
	}
}

func TestClosedAndDraft(t *testing.T) {
	e := newEnv(t)
	write(t, filepath.Join(e.ghDir, "pr.json"), prJSON("aaaa111", "OPEN", true, "someone"))
	r := e.enqueue(true)
	e.processOne()
	got := e.get(r.ID)
	if got.Status != "waiting_draft" || got.NextAttemptAt == nil || !got.NextAttemptAt.After(time.Now()) || got.Attempts != 0 {
		t.Fatalf("draft: %+v", got)
	}

	write(t, filepath.Join(e.ghDir, "pr.json"), prJSON("aaaa111", "MERGED", false, "someone"))
	_, _ = e.app.Pool.Exec(context.Background(), "UPDATE reviews SET next_attempt_at = now() WHERE id = $1", r.ID)
	e.processOne()
	if got := e.get(r.ID); got.Status != "skipped" || got.RunID != nil {
		t.Fatalf("closed: %+v", got)
	}
}

func TestStopBlocksUntilResumed(t *testing.T) {
	e := newEnv(t)
	r := e.enqueue(true)
	stopped, err := e.app.Reviews.StopReview(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stopped.Status != "stopped" || !stopped.Blocked || stopped.NextAttemptAt != nil {
		t.Fatalf("stopped: %+v", stopped)
	}
	if ok, _ := e.app.Reviews.ProcessNext(context.Background()); ok {
		t.Fatal("a stopped review launched")
	}
	resumed, err := e.app.Reviews.Resume(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Status != "queued" || resumed.Blocked {
		t.Fatalf("resumed: %+v", resumed)
	}
	e.processOne()
}

func TestPauseAndUsageGateBlockLaunches(t *testing.T) {
	e := newEnv(t)
	e.enqueue(true)
	e.patch(`{"review":{"paused":true}}`)
	if ok, _ := e.app.Reviews.ProcessNext(context.Background()); ok {
		t.Fatal("launched while paused")
	}
	e.patch(`{"review":{"paused":false}}`)
	_ = e.app.Gate.ObserveJSON([]byte(`{"status":"allowed","unifiedWindows":{"five_hour":{"utilization":0.95,"resetsAt":4102444800}}}`))
	if ok, _ := e.app.Reviews.ProcessNext(context.Background()); ok {
		t.Fatal("launched while the plan limit guard was closed")
	}
}

func TestPostingPolicies(t *testing.T) {
	e := newEnv(t)
	e.setPublish(true)
	e.patch(`{"review":{"postOnlyBlocking":true}}`)
	r := e.enqueue(false)
	e.processOne()
	got := e.get(r.ID)
	disp := map[string]string{}
	for _, f := range got.Findings {
		disp[f.Severity] = f.Disposition
	}
	if disp["P1"] != "inline" || disp["P2"] != "withheld" || disp["P3"] != "withheld" {
		t.Fatalf("only-blocking dispositions: %v", disp)
	}
	if b := e.posted(1)["body"].(string); strings.Contains(b, "Missing test") {
		t.Fatalf("withheld finding posted: %q", b)
	}

	// Silent approval: an approving review with no text.
	t.Setenv("FAKE_CLAUDE_STREAM", findingsStream(t))
	e.patch(`{"review":{"silentApprove":true}}`)
	r2, _ := e.app.Reviews.Rerun(context.Background(), r.ID, false)
	e.processOne()
	p := e.posted(2)
	if p["event"] != "APPROVE" || p["body"] != "" {
		t.Fatalf("silent approve: %v", p)
	}
	if got := e.get(r2.ID); got.Published.State != "APPROVED" {
		t.Fatalf("published state: %s", got.Published.State)
	}
}

func TestRecoveryAfterCrash(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, err := e.app.Pool.Exec(ctx, `INSERT INTO reviews (repo_owner, repo_name, pr_number, pr_url, status, publish_state)
		VALUES ('acme', 'widgets', 1, 'u1', 'running', 'posting'), ('acme', 'widgets', 2, 'u2', 'running', 'none')`)
	if err != nil {
		t.Fatal(err)
	}
	unknown, requeued, err := review.Recover(ctx, e.app.Pool)
	if err != nil || unknown != 1 || requeued != 1 {
		t.Fatalf("recover: %d %d %v", unknown, requeued, err)
	}
	var st1, ps1, st2 string
	_ = e.app.Pool.QueryRow(ctx, "SELECT status, publish_state FROM reviews WHERE pr_number = 1").Scan(&st1, &ps1)
	_ = e.app.Pool.QueryRow(ctx, "SELECT status FROM reviews WHERE pr_number = 2").Scan(&st2)
	if st1 != "needs_attention" || ps1 != "unknown" || st2 != "queued" {
		t.Fatalf("after recovery: %s/%s and %s", st1, ps1, st2)
	}
}

func TestEnqueueRejectsBadLinksAndDeduplicates(t *testing.T) {
	e := newEnv(t)
	if _, err := e.app.Reviews.Enqueue(context.Background(), []string{"https://example.com/x"}, true); err == nil {
		t.Fatal("bad link accepted")
	}
	a := e.enqueue(true)
	rs, err := e.app.Reviews.Enqueue(context.Background(), []string{"acme/widgets#7"}, true)
	if err != nil || rs[0].ID != a.ID {
		t.Fatalf("same pull request should return the live review: %v %v", rs, err)
	}
}

// Queue rules: first in, first out within capacity; a prioritized review jumps the queue and
// may use one slot above capacity, never two.
func TestQueueOrderAndPriorityCapacity(t *testing.T) {
	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	s := app.Reviews
	ctx := context.Background()
	if _, err := app.Settings.Patch(ctx, []byte(`{"review":{"concurrency":1}}`)); err != nil {
		t.Fatal(err)
	}

	var ids []string
	for n := 1; n <= 4; n++ {
		rs, err := s.Enqueue(ctx, []string{"acme/widgets#" + strconv.Itoa(n)}, true)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rs[0].ID)
	}

	claimOne := func() *review.Review {
		r, err := s.ClaimForTest(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	first := claimOne()
	if first == nil || first.ID != ids[0] {
		t.Fatalf("first claim should be the oldest: %+v", first)
	}
	if r := claimOne(); r != nil {
		t.Fatalf("claimed above capacity without priority: %s", r.ID)
	}
	if _, err := s.Prioritize(ctx, ids[2]); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prioritize(ctx, ids[3]); err != nil {
		t.Fatal(err)
	}
	extra := claimOne()
	if extra == nil || extra.ID != ids[2] {
		t.Fatalf("the oldest prioritized review should take the extra slot: %+v", extra)
	}
	if r := claimOne(); r != nil {
		t.Fatalf("a second reviewer above capacity was allowed: %s", r.ID)
	}

	// When the first finishes, the remaining prioritized review goes before the older normal one.
	s.ReleaseForTest(first.ID)
	s.ReleaseForTest(extra.ID)
	next := claimOne()
	if next == nil || next.ID != ids[3] {
		t.Fatalf("prioritized review should jump the queue: %+v", next)
	}
}
