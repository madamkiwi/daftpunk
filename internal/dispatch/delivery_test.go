package dispatch_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/dispatch"
	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/testutil"
	"github.com/madamkiwi/daftpunk/internal/workflow"
)

// fakeGitHub keeps pull requests in memory. Heads come from the bare repository the branch was
// really pushed to, so a merge is pinned to a real commit.
type fakeGitHub struct {
	t         *testing.T
	bare      string
	mu        sync.Mutex
	prs       map[int]*ghcli.PullRequest
	next      int
	checks    []ghcli.Check
	mergeable string
	createErr error
	mergeErr  error
	writes    []string
	bodies    []string
	threads   []ghcli.ReviewThread
	required  []string
	rerunErr  error
}

func (f *fakeGitHub) head(branch string) string {
	out, err := exec.Command(testutil.RealGit(f.t), "-C", f.bare, "rev-parse", "refs/heads/"+branch).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (f *fakeGitHub) FindOpenPR(_ context.Context, _, _, branch string) (*ghcli.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pr := range f.prs {
		if pr.Head.Ref == branch && pr.State == "open" {
			cp := *pr
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *fakeGitHub) CreatePR(_ context.Context, _, _, head, base, _, body string) (*ghcli.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, "create "+head)
	if f.createErr != nil {
		err := f.createErr
		if strings.Contains(err.Error(), "already exists") {
			f.addLocked(head, base, body)
		}
		return nil, err
	}
	return f.addLocked(head, base, body), nil
}

func (f *fakeGitHub) addLocked(head, base, body string) *ghcli.PullRequest {
	if f.prs == nil {
		f.prs = map[int]*ghcli.PullRequest{}
	}
	f.next++
	pr := &ghcli.PullRequest{Number: f.next, HTMLURL: "https://github.com/acme/widgets/pull/" + string(rune('0'+f.next)), State: "open"}
	pr.Head.Ref, pr.Base.Ref = head, base
	f.prs[pr.Number] = pr
	f.bodies = append(f.bodies, body)
	cp := *pr
	return &cp
}

func (f *fakeGitHub) GetPR(_ context.Context, _, _ string, n int) (*ghcli.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.prs[n]
	if !ok {
		return nil, &ghcli.Error{Status: 404, Err: errors.New("not found")}
	}
	cp := *pr
	cp.Head.SHA = f.head(pr.Head.Ref)
	cp.MergeableState = f.mergeable
	if cp.MergeableState == "" {
		cp.MergeableState = "clean"
	}
	return &cp, nil
}

func (f *fakeGitHub) Checks(context.Context, string, string, string) ([]ghcli.Check, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ghcli.Check{}, f.checks...), nil
}

func (f *fakeGitHub) RequiredChecks(context.Context, string, string, string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.required...), nil
}

func (f *fakeGitHub) UpdateBranch(_ context.Context, _, _ string, n int, expected string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, "update-branch "+expected)
	f.mergeable = "clean"
	return nil
}

func (f *fakeGitHub) MergePR(_ context.Context, _, _ string, n int, sha, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, "merge "+sha)
	if f.mergeErr != nil {
		return f.mergeErr
	}
	pr := f.prs[n]
	if sha != f.head(pr.Head.Ref) {
		return &ghcli.Error{Status: 409, Err: errors.New("head moved")}
	}
	pr.Merged, pr.State = true, "closed"
	return nil
}

func (f *fakeGitHub) RerunFailedJobs(_ context.Context, _, _ string, runID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rerunErr != nil {
		return f.rerunErr
	}
	f.writes = append(f.writes, fmt.Sprintf("rerun:%d", runID))
	return nil
}

func (f *fakeGitHub) ReviewThreads(context.Context, string, string, int) ([]ghcli.ReviewThread, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ghcli.ReviewThread{}, f.threads...), nil
}

func (f *fakeGitHub) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, w := range f.writes {
		if strings.HasPrefix(w, prefix) {
			n++
		}
	}
	return n
}

func withGitHub(en *env, publish, merge bool) *fakeGitHub {
	en.t.Helper()
	f := &fakeGitHub{t: en.t, bare: en.dir + "/remote.git", checks: []ghcli.Check{{Name: "build", State: "success"}}}
	en.app.Dispatcher.GitHub = f
	en.app.Tools.Publisher.GitHub = f
	patch := `{"dispatch":{"publish":` + boolText(publish) + `,"merge":` + boolText(merge) + `}}`
	if _, err := en.app.Settings.Patch(context.Background(), []byte(patch)); err != nil {
		en.t.Fatal(err)
	}
	return f
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// implement runs the implement phase with a worker that commits and submits.
func (en *env) implement(id string) {
	en.t.Helper()
	en.worker([]string{"claim\t{}", "submit\t{\"summary\":\"Added a greeting\"}"},
		map[string]string{"FAKE_CLAUDE_TOUCH": "greeting.txt", "FAKE_CLAUDE_COMMIT": "1"})
	en.dispatch()
}

func TestPublishPushesAndOpensOnePullRequest(t *testing.T) {
	en := setup(t)
	gh := withGitHub(en, true, false)
	id := en.started(1, "Fast Track")
	en.implement(id)

	s := en.ticket(id)
	if s.Phase != "ci" {
		t.Fatalf("after publishing, CI is next: %+v", s)
	}
	if gh.head("1-add-a-greeting") == "" {
		t.Fatal("the branch was not pushed")
	}
	if gh.count("create") != 1 || !strings.Contains(gh.bodies[0], "Closes acme/widgets#1") || !strings.Contains(gh.bodies[0], "daftpunk:ticket:") {
		t.Fatalf("one pull request that closes the issue: %v %v", gh.writes, gh.bodies)
	}
	var prNumber int
	var out string
	en.row(`SELECT pr_number FROM tickets WHERE id::text = $1`, &prNumber, id)
	en.row(`SELECT outputs->'implement'::text FROM tickets WHERE id::text = $1`, &out, id)
	if prNumber != 1 || !strings.Contains(out, `"pullRequestNumber": 1`) || !strings.Contains(out, `"dryRun": false`) {
		t.Fatalf("the ticket records its pull request: %d %s", prNumber, out)
	}

	// Design rule R9: publishing again reuses the open pull request.
	if _, err := en.app.Tools.Publisher.Publish(context.Background(), id, "again"); err != nil {
		t.Fatal(err)
	}
	if gh.count("create") != 1 {
		t.Fatalf("a second pull request was opened: %v", gh.writes)
	}
}

func TestPublishOffPushesNothing(t *testing.T) {
	en := setup(t)
	gh := withGitHub(en, false, false)
	id := en.started(1, "Fast Track")
	en.implement(id)
	en.dispatch()
	if gh.head("1-add-a-greeting") != "" || len(gh.writes) != 0 {
		t.Fatalf("publishing is off, yet something was written: %v", gh.writes)
	}
	if s := en.ticket(id); s.Phase != "ci" || !strings.Contains(s.Reason, "waiting for a pull request") {
		t.Fatalf("the CI gate waits for a pull request: %+v", en.ticket(id))
	}
}

func TestCheckGateLoopsBackThenMergePinnedToHead(t *testing.T) {
	en := setup(t)
	gh := withGitHub(en, true, false)
	id := en.started(1, "Fast Track")
	en.implement(id)

	gh.checks = []ghcli.Check{{Name: "build", State: "pending"}}
	en.dispatch()
	if s := en.ticket(id); s.Phase != "ci" || !strings.Contains(s.Reason, "waiting for checks: build") {
		t.Fatalf("pending checks wait: %+v", s)
	}
	gh.checks = []ghcli.Check{{Name: "build", State: "failure"}}
	en.worker(nil, nil) // the implement worker that starts after the loop back does nothing
	en.dispatch()
	var jumps int
	en.row(`SELECT count(*) FROM ticket_events WHERE ticket_id::text = $1 AND kind = 'phase_jump'`, &jumps, id)
	if jumps != 1 {
		t.Fatalf("failing checks send the ticket back to implement: %+v", en.ticket(id))
	}

	en.implement(id)
	gh.checks = []ghcli.Check{{Name: "build", State: "success"}}
	en.dispatch() // the gate passes
	en.dispatch() // the merge loop looks at the merge phase
	if s := en.ticket(id); s.Phase != "merge" || !strings.Contains(s.Reason, "merging is off") {
		t.Fatalf("passing checks reach the merge, which waits while merging is off: %+v", s)
	}

	if _, err := en.app.Settings.Patch(context.Background(), []byte(`{"dispatch":{"merge":true}}`)); err != nil {
		t.Fatal(err)
	}
	gh.mergeable = "behind"
	en.dispatch()
	if gh.count("update-branch") != 1 || gh.count("merge") != 0 {
		t.Fatalf("a branch behind its base is updated first: %v", gh.writes)
	}
	en.dispatch()
	head := gh.head("1-add-a-greeting")
	if gh.count("merge "+head) != 1 {
		t.Fatalf("the merge is pinned to the checked head %s: %v", head, gh.writes)
	}
	if s := en.ticket(id); s.State != "closed" {
		t.Fatalf("merging finishes the workflow: %+v", s)
	}
}

func TestMergeOutcomes(t *testing.T) {
	en := setup(t)
	gh := withGitHub(en, true, true)
	id := en.started(1, "Fast Track")
	en.implement(id)
	en.dispatch() // CI passes; the merge phase becomes ready

	gh.mergeErr = &ghcli.Error{Status: 405, Err: errors.New("not mergeable")}
	en.dispatch()
	if s := en.ticket(id); s.Phase != "merge" || s.PhaseStatus != "ready" {
		t.Fatalf("a refused merge goes back to ready, nothing was written: %+v", s)
	}
	gh.mergeErr = errors.New("connection reset")
	en.dispatch()
	s := en.ticket(id)
	if s.PhaseStatus != "failed" || !strings.Contains(s.Reason, "unknown") {
		t.Fatalf("a merge with an unknown outcome fails and waits: %+v", s)
	}
	before := gh.count("merge")
	en.dispatch()
	if gh.count("merge") != before {
		t.Fatal("a merge with an unknown outcome was repeated")
	}
}

func TestPullRequestCreationOutcomes(t *testing.T) {
	en := setup(t)
	gh := withGitHub(en, true, false)
	gh.createErr = &ghcli.Error{Status: 422, Err: errors.New("exit status 1"), Stderr: "gh: Validation Failed: A pull request already exists for acme:1-add-a-greeting (HTTP 422)"}
	id := en.started(1, "Fast Track")
	en.implement(id)
	if s := en.ticket(id); s.Phase != "ci" {
		t.Fatalf("an existing pull request counts as success: %+v", s)
	}

	other := en.started(2, "Fast Track")
	gh.createErr = errors.New("connection reset")
	en.implement(other)
	s := en.ticket(other)
	if s.PhaseStatus != "failed" || !strings.Contains(s.Reason, "unknown") {
		t.Fatalf("an unknown outcome fails the phase: %+v", s)
	}
}

func TestConflictResolver(t *testing.T) {
	en := setup(t)
	gh := withGitHub(en, true, true)
	id := en.started(1, "Fast Track")
	en.implement(id)
	en.dispatch() // CI passes; merge is next

	gh.mergeable = "dirty"
	args, _, _ := en.worker([]string{"claim\t{}", "submit\t{\"summary\":\"Merged main and kept both changes\"}"},
		map[string]string{"FAKE_CLAUDE_TOUCH": "resolved.txt", "FAKE_CLAUDE_COMMIT": "1"})
	en.dispatch()
	if !strings.Contains(read(t, args), "git merge") {
		t.Fatalf("the resolver is told which commit to merge:\n%s", read(t, args))
	}
	var runs string
	en.row(`SELECT a.signals->>'conflictRuns' FROM phase_attempts a JOIN tickets t ON t.phase_attempt_id = a.id WHERE t.id::text = $1`, &runs, id)
	if s := en.ticket(id); s.Phase != "merge" || s.PhaseStatus != "ready" || runs != "1" {
		t.Fatalf("after a resolution the merge loop checks again: %+v runs=%s", s, runs)
	}
	gh.mergeable = "clean"
	en.dispatch()
	if s := en.ticket(id); s.State != "closed" {
		t.Fatalf("the resolved pull request merges: %+v", s)
	}

	// After the limit, the ticket asks the operator.
	other := en.started(2, "Fast Track")
	en.implement(other)
	en.dispatch()
	en.exec(`UPDATE phase_attempts a SET signals = '{"conflictRuns": 5}' FROM tickets t WHERE t.phase_attempt_id = a.id AND t.id::text = $1`, other)
	gh.mergeable = "dirty"
	en.dispatch()
	if s := en.ticket(other); s.State != "awaiting_input" || !strings.Contains(s.Reason, "still conflicts") {
		t.Fatalf("too many conflicts ask the operator: %+v", s)
	}
}

func customWorkflow(en *env, name string, phases []workflow.Phase) string {
	en.t.Helper()
	w, err := en.app.Workflows.Create(context.Background(), workflow.Input{Name: &name, Phases: &phases})
	if err != nil {
		en.t.Fatal(err)
	}
	return w.Name
}

func signBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func (en *env) hook(attempt string, body string, signed bool) int {
	en.t.Helper()
	req, _ := http.NewRequest("POST", en.srv.URL+"/hooks/attempts/"+attempt, bytes.NewBufferString(body))
	if signed {
		req.Header.Set(dispatch.SignatureHeader, signBody(dispatch.HookSecret(en.app.DispatcherKey, attempt), []byte(body)))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		en.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func (en *env) attempt(id string) string {
	var a string
	en.row(`SELECT phase_attempt_id::text FROM tickets WHERE id::text = $1`, &a, id)
	return a
}

func TestWebhookAndHTTPCheckGate(t *testing.T) {
	en := setup(t)
	withGitHub(en, false, false)
	var healthy atomic.Bool
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if healthy.Load() {
			w.WriteHeader(200)
			return
		}
		w.WriteHeader(503)
	}))
	defer ext.Close()
	name := customWorkflow(en, "Gated", []workflow.Phase{{Key: "wait", Name: "Wait", Type: "gate",
		Conditions: []workflow.Condition{{Type: "webhook"}, {Type: "http_check", URL: ext.URL}}}})
	id := en.started(1, name)
	attempt := en.attempt(id)

	en.dispatch()
	if s := en.ticket(id); !strings.Contains(s.Reason, "the inbound webhook") || !strings.Contains(s.Reason, "answered 503") {
		t.Fatalf("the gate says what it waits for: %+v", s)
	}
	if code := en.hook(attempt, `{"build":"ok"}`, false); code != 401 {
		t.Fatalf("an unsigned hook: %d", code)
	}
	if code := en.hook(attempt, `{"build":"ok"}`, true); code != 200 {
		t.Fatalf("a signed hook: %d", code)
	}
	en.dispatch()
	if s := en.ticket(id); s.State == "closed" || !strings.Contains(s.Reason, "HTTP check") {
		t.Fatalf("the webhook alone is not enough: %+v", s)
	}
	healthy.Store(true)
	en.dispatch()
	if s := en.ticket(id); s.State != "closed" {
		t.Fatalf("both conditions met pass the gate: %+v", s)
	}
	if code := en.hook(attempt, `{}`, true); code != 409 {
		t.Fatalf("a hook for a finished attempt is refused: %d", code)
	}
}

func TestExternalPhases(t *testing.T) {
	en := setup(t)
	withGitHub(en, false, false)
	var calls, polls atomic.Int32
	var callStatus atomic.Int32
	callStatus.Store(200)
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/call":
			calls.Add(1)
			w.WriteHeader(int(callStatus.Load()))
			_, _ = w.Write([]byte(`{"deployed":true}`))
		case "/poll":
			if polls.Add(1) < 2 {
				_, _ = w.Write([]byte(`{"status":"pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"succeeded","output":{"version":"1.2"}}`))
		}
	}))
	defer ext.Close()

	call := customWorkflow(en, "Call", []workflow.Phase{{Key: "deploy", Name: "Deploy", Type: "external",
		External: &workflow.External{Mode: "call", URL: ext.URL + "/call"}}})
	ok := en.started(1, call)
	en.dispatch()
	var out string
	en.row(`SELECT outputs::text FROM tickets WHERE id::text = $1`, &out, ok)
	if s := en.ticket(ok); s.State != "closed" || !strings.Contains(out, `"deployed": true`) {
		t.Fatalf("a successful call finishes the phase: %+v %s", s, out)
	}

	callStatus.Store(502)
	bad := en.started(2, call)
	en.dispatch()
	en.dispatch()
	if s := en.ticket(bad); s.PhaseStatus != "failed" || !strings.Contains(s.Reason, "unknown") || calls.Load() != 2 {
		t.Fatalf("an unknown outcome fails without calling again: %+v calls=%d", s, calls.Load())
	}

	poll := customWorkflow(en, "Poll", []workflow.Phase{{Key: "wait", Name: "Wait", Type: "external",
		External: &workflow.External{Mode: "poll", URL: ext.URL + "/poll", PollSeconds: 1}}})
	p := en.started(3, poll)
	en.dispatch()
	if s := en.ticket(p); s.State == "closed" {
		t.Fatal("a pending poll keeps waiting")
	}
	en.exec(`UPDATE phase_attempts SET checked_at = now() - interval '1 minute'`)
	en.dispatch()
	if s := en.ticket(p); s.State != "closed" {
		t.Fatalf("a succeeded poll finishes: %+v", s)
	}

	cb := customWorkflow(en, "Callback", []workflow.Phase{{Key: "wait", Name: "Wait", Type: "external",
		External: &workflow.External{Mode: "callback"}}})
	c := en.started(4, cb)
	en.dispatch()
	if code := en.hook(en.attempt(c), `{"status":"maybe"}`, true); code != 400 {
		t.Fatalf("a malformed callback: %d", code)
	}
	if code := en.hook(en.attempt(c), `{"status":"succeeded","output":{"ok":true}}`, true); code != 200 {
		t.Fatalf("a callback: %d", code)
	}
	en.dispatch()
	if s := en.ticket(c); s.State != "closed" {
		t.Fatalf("a successful callback finishes: %+v", s)
	}
}

// Design rule R9 at startup: a call that may have been in flight is not repeated.
func TestRecoveryDoesNotRepeatAnExternalCall(t *testing.T) {
	en := setup(t)
	call := customWorkflow(en, "Call", []workflow.Phase{{Key: "deploy", Name: "Deploy", Type: "external",
		External: &workflow.External{Mode: "call", URL: "http://127.0.0.1:1/never"}}})
	id := en.started(1, call)
	if err := en.app.Engine.Begin(context.Background(), id, en.attempt(id), "dispatcher"); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatch.Recover(context.Background(), en.app.Pool, en.app.Engine, 3); err != nil {
		t.Fatal(err)
	}
	if s := en.ticket(id); s.PhaseStatus != "failed" || !strings.Contains(s.Reason, "not repeated") {
		t.Fatalf("an interrupted call fails instead of repeating: %+v", s)
	}
}
