package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/tickets"
	"github.com/madamkiwi/daftpunk/internal/workflow"
)

// step is a current gate, external, or merge phase the reconcile loop checks.
type step struct {
	ticket, attempt, status, ref, owner, repo, title string
	phase                                            workflow.Phase
	prNumber                                         *int
	prHead                                           string
	approved                                         bool
	signals                                          map[string]any
	startedAt, checkedAt                             *time.Time
}

// evaluate checks every current gate, external phase, and merge phase on projects with dispatch on.
// It returns how many phases it moved.
func (d *Dispatcher) evaluate(ctx context.Context) (int, error) {
	rows, err := d.Pool.Query(ctx, `SELECT t.id::text, a.id::text, a.status,
			t.repo_owner || '/' || t.repo_name || '#' || coalesce(t.issue_number, 0), t.repo_owner, t.repo_name, t.title,
			t.current_phase, v.phases, t.pr_number, t.pr_head_sha, a.approved_at IS NOT NULL, a.signals, a.started_at, a.checked_at
		FROM tickets t JOIN projects p ON p.id = t.project_id JOIN workflow_versions v ON v.id = t.workflow_version_id
		JOIN phase_attempts a ON a.id = t.phase_attempt_id
		WHERE t.workflow_status = 'in_progress' AND a.status IN ('ready', 'running', 'blocked') AND t.kind = 'issue'
			AND p.followed AND p.dispatch_enabled AND NOT p.closed
		ORDER BY t.priority, t.started_at`)
	if err != nil {
		return 0, err
	}
	var steps []step
	for rows.Next() {
		var s step
		var key string
		var raw, signals []byte
		if err := rows.Scan(&s.ticket, &s.attempt, &s.status, &s.ref, &s.owner, &s.repo, &s.title, &key, &raw, &s.prNumber,
			&s.prHead, &s.approved, &signals, &s.startedAt, &s.checkedAt); err != nil {
			rows.Close()
			return 0, err
		}
		var phases []workflow.Phase
		_ = json.Unmarshal(raw, &phases)
		s.signals = map[string]any{}
		_ = json.Unmarshal(signals, &s.signals)
		for _, p := range phases {
			if p.Key == key && (p.Type == "gate" || p.Type == "external" || (p.Type == "action" && p.Action == "merge_pr")) {
				s.phase = p
				steps = append(steps, s)
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	moved := 0
	for _, s := range steps {
		d.mu.Lock()
		_, busy := d.running[s.attempt]
		d.mu.Unlock()
		if busy {
			continue // a conflict resolver is working this merge phase
		}
		var ok bool
		var err error
		switch s.phase.Type {
		case "gate":
			ok, err = d.gate(ctx, s)
		case "external":
			ok, err = d.external(ctx, s)
		case "action":
			ok, err = d.merge(ctx, s)
		}
		if err != nil {
			d.log().Warn("dispatch: checking a phase failed", "ticket", s.ticket, "phase", s.phase.Key, "error", err)
		}
		if ok {
			moved++
		}
	}
	return moved, nil
}

func (d *Dispatcher) http() *http.Client {
	if d.HTTP != nil {
		return d.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// checkPR reads the ticket's pull request checks on its current head. It returns the head, the
// failing and pending check names, the failing checks that were cancelled rather than failed, and
// a reason when it cannot tell.
func (d *Dispatcher) checkPR(ctx context.Context, s step, names []string) (pr *ghcli.PullRequest, failing, pending []string,
	cancelled []ghcli.Check, reason string, err error) {
	if s.prNumber == nil {
		return nil, nil, nil, nil, "waiting for a pull request (publishing is off, or the ticket has none yet)", nil
	}
	pr, err = d.GitHub.GetPR(ctx, s.owner, s.repo, *s.prNumber)
	if err != nil {
		return nil, nil, nil, nil, "", err
	}
	checks, err := d.GitHub.Checks(ctx, s.owner, s.repo, pr.Head.SHA)
	if err != nil {
		return pr, nil, nil, nil, "", err
	}
	byName := map[string]string{}
	full := map[string]ghcli.Check{}
	for _, c := range checks {
		byName[c.Name] = c.State
		full[c.Name] = c
	}
	want := names
	if len(want) == 0 {
		// Every required check, whether or not it has reported yet, and every check that has. A
		// gate that looked only at reported checks passed seconds after a push, before slower
		// checks (and review bots) existed.
		seen := map[string]bool{}
		for _, n := range d.requiredChecks(ctx, s.owner, s.repo, pr.Base.Ref) {
			seen[n] = true
		}
		for n := range byName {
			seen[n] = true
		}
		for n := range seen {
			want = append(want, n)
		}
		sort.Strings(want)
	}
	for _, n := range want {
		switch byName[n] {
		case "success":
		case "failure":
			failing = append(failing, n)
			if full[n].Cancelled {
				cancelled = append(cancelled, full[n])
			}
		default: // pending, or a named check that has not reported yet
			pending = append(pending, n)
		}
	}
	return pr, failing, pending, cancelled, "", nil
}

// requiredTTL is how long a base branch's required checks are trusted before they are read again.
const requiredTTL = 5 * time.Minute

type requiredChecks struct {
	names []string
	at    time.Time
}

// requiredChecks returns the checks the base branch's rules require. A read failure is logged and
// treated as none required, so the gate falls back to the checks that have reported.
func (d *Dispatcher) requiredChecks(ctx context.Context, owner, repo, base string) []string {
	if base == "" {
		return nil
	}
	key := owner + "/" + repo + "@" + base
	d.reqMu.Lock()
	if e, ok := d.required[key]; ok && time.Since(e.at) < requiredTTL {
		d.reqMu.Unlock()
		return e.names
	}
	d.reqMu.Unlock()
	names, err := d.GitHub.RequiredChecks(ctx, owner, repo, base)
	if err != nil {
		d.log().Warn("dispatch: reading required checks failed; using the checks that have reported", "repo", key, "error", err)
		return nil
	}
	d.reqMu.Lock()
	if d.required == nil {
		d.required = map[string]requiredChecks{}
	}
	d.required[key] = requiredChecks{names: names, at: time.Now()}
	d.reqMu.Unlock()
	return names
}

// gate evaluates every condition. All met: the gate succeeds. Failing GitHub checks fail it, so
// its on-failure jump applies. Otherwise it stays blocked with what it waits for.
func (d *Dispatcher) gate(ctx context.Context, s step) (bool, error) {
	var waits []string
	output := map[string]any{}
	for _, c := range s.phase.Conditions {
		switch c.Type {
		case "human_approval":
			if !s.approved {
				waits = append(waits, "your approval")
			}
		case "github_checks":
			pr, failing, pending, cancelled, reason, err := d.checkPR(ctx, s, c.Checks)
			if err != nil {
				return false, err
			}
			switch {
			case reason != "":
				waits = append(waits, reason)
			case len(failing) > 0:
				// A job that was cancelled before it finished says nothing about the code, and a
				// worker cannot run it again, so the dispatcher runs it again once per head first.
				if rerun, err := d.rerunCancelled(ctx, s, pr, cancelled); err != nil {
					return false, err
				} else if len(rerun) > 0 {
					waits = append(waits, "cancelled checks to run again ("+strings.Join(rerun, ", ")+")")
					break
				}
				// A review bot's failing check whose comments the worker has all answered is passed
				// over: only a person resolving the threads would turn it green.
				if waived, err := d.waiveReviewBotChecks(ctx, s, pr, failing); err != nil {
					return false, err
				} else if waived {
					output["waivedChecks"] = failing
					failing = nil
					break
				}
				// Review bots often report a failing check along with their comments, so the worker
				// gets the comments on this same trip back. A read failure only loses the comments.
				msg := "checks failed on " + shortSHA(pr.Head.SHA) + ": " + strings.Join(failing, ", ")
				n, cerr := d.recordReviewComments(ctx, s, pr)
				if cerr != nil {
					d.log().Warn("dispatch: reading review comments failed", "ticket", s.ticket, "error", cerr)
				}
				if n > 0 {
					msg += fmt.Sprintf(" (%d unresolved review comment(s) sent with it)", n)
				}
				return true, d.Engine.Fail(ctx, s.ticket, s.attempt, msg, tickets.SourceDispatcher)
			}
			if reason != "" || len(failing) > 0 {
				break
			}
			if sent, err := d.sendBackReviewComments(ctx, s, pr); sent || err != nil {
				return sent, err
			}
			if len(pending) > 0 {
				waits = append(waits, "checks: "+strings.Join(pending, ", "))
			} else {
				output["checkedHead"] = pr.Head.SHA
			}
		case "webhook":
			if _, ok := s.signals["webhook"]; !ok {
				waits = append(waits, "the inbound webhook")
			} else {
				output["webhook"] = s.signals["webhook"]
			}
		case "http_check":
			code, err := d.httpGet(ctx, c.URL)
			if err != nil || code < 200 || code > 299 {
				msg := fmt.Sprintf("the HTTP check (%s answered %d)", c.URL, code)
				if err != nil {
					msg = "the HTTP check (" + clip(err.Error(), 120) + ")"
				}
				waits = append(waits, msg)
			}
		}
	}
	if len(waits) > 0 {
		return false, d.Engine.Note(ctx, s.ticket, s.attempt, "waiting for "+strings.Join(waits, " and "))
	}
	return true, d.Engine.Succeed(ctx, s.ticket, s.attempt, output, tickets.SourceDispatcher)
}

func (d *Dispatcher) httpGet(ctx context.Context, url string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := d.http().Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	return resp.StatusCode, nil
}

// external runs an external phase. A call is made once: the attempt is claimed first, and an
// answer that is neither success nor a refusal fails the phase rather than calling again
// (design rule R9). A callback waits for a signed request to the attempt's hook. A poll asks the
// URL every pollSeconds until it reports succeeded or failed.
func (d *Dispatcher) external(ctx context.Context, s step) (bool, error) {
	x := s.phase.External
	if x == nil {
		return false, nil
	}
	if s.status == "ready" {
		if err := d.Engine.Begin(ctx, s.ticket, s.attempt, tickets.SourceDispatcher); err != nil {
			return false, nil // dependencies or a race; the next pass tries again
		}
		now := time.Now()
		s.startedAt, s.status = &now, "running"
		if x.Mode == "call" {
			return true, d.call(ctx, s)
		}
		if x.Mode == "callback" {
			return true, d.Engine.Note(ctx, s.ticket, s.attempt, "waiting for the callback at "+d.HookURL(s.attempt))
		}
	}
	timeout := time.Duration(x.TimeoutMinutes) * time.Minute
	if timeout <= 0 {
		timeout = time.Hour
	}
	if cb, ok := s.signals["callback"].(map[string]any); ok && x.Mode == "callback" {
		out, _ := cb["output"].(map[string]any)
		if cb["status"] == "succeeded" {
			return true, d.Engine.Succeed(ctx, s.ticket, s.attempt, out, tickets.SourceDispatcher)
		}
		reason, _ := cb["reason"].(string)
		return true, d.Engine.Fail(ctx, s.ticket, s.attempt, "the external system reported failure: "+reason, tickets.SourceDispatcher)
	}
	if s.startedAt != nil && time.Since(*s.startedAt) > timeout {
		return true, d.Engine.Fail(ctx, s.ticket, s.attempt, fmt.Sprintf("no answer within %s", timeout), tickets.SourceDispatcher)
	}
	if x.Mode == "poll" {
		every := time.Duration(x.PollSeconds) * time.Second
		if every <= 0 {
			every = time.Minute
		}
		if s.checkedAt != nil && time.Since(*s.checkedAt) < every {
			return false, nil
		}
		return d.poll(ctx, s)
	}
	return false, nil
}

func (d *Dispatcher) payload(s step) []byte {
	b, _ := json.Marshal(map[string]any{"ticket": s.ref, "title": s.title, "phase": s.phase.Key, "attempt": s.attempt,
		"callbackUrl": d.HookURL(s.attempt)})
	return b
}

func (d *Dispatcher) call(ctx context.Context, s step) error {
	req, err := http.NewRequestWithContext(ctx, "POST", s.phase.External.URL, bytes.NewReader(d.payload(s)))
	if err != nil {
		return d.Engine.Fail(ctx, s.ticket, s.attempt, "bad call address: "+err.Error(), tickets.SourceDispatcher)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http().Do(req)
	if err != nil {
		return d.Engine.Fail(ctx, s.ticket, s.attempt, "the call's outcome is unknown, so it was not repeated: "+clip(err.Error(), 300),
			tickets.SourceDispatcher)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		out := map[string]any{"status": resp.StatusCode}
		var parsed any
		if json.Unmarshal(body, &parsed) == nil {
			out["response"] = parsed
		} else {
			out["response"] = clip(string(body), 2000)
		}
		return d.Engine.Succeed(ctx, s.ticket, s.attempt, out, tickets.SourceDispatcher)
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return d.Engine.Fail(ctx, s.ticket, s.attempt, fmt.Sprintf("the call was refused (%d): %s", resp.StatusCode, clip(string(body), 300)),
			tickets.SourceDispatcher)
	}
	return d.Engine.Fail(ctx, s.ticket, s.attempt, fmt.Sprintf("the call's outcome is unknown (%d), so it was not repeated", resp.StatusCode),
		tickets.SourceDispatcher)
}

func (d *Dispatcher) poll(ctx context.Context, s step) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", s.phase.External.URL, nil)
	if err != nil {
		return true, d.Engine.Fail(ctx, s.ticket, s.attempt, "bad poll address: "+err.Error(), tickets.SourceDispatcher)
	}
	resp, err := d.http().Do(req)
	if err != nil {
		return false, d.Engine.Note(ctx, s.ticket, s.attempt, "polling: "+clip(err.Error(), 200))
	}
	defer resp.Body.Close()
	var answer struct {
		Status string         `json:"status"`
		Output map[string]any `json:"output"`
		Reason string         `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&answer)
	switch answer.Status {
	case "succeeded":
		return true, d.Engine.Succeed(ctx, s.ticket, s.attempt, answer.Output, tickets.SourceDispatcher)
	case "failed":
		return true, d.Engine.Fail(ctx, s.ticket, s.attempt, "the external system reported failure: "+answer.Reason, tickets.SourceDispatcher)
	}
	return false, d.Engine.Note(ctx, s.ticket, s.attempt, fmt.Sprintf("polling: the external system says %q", answer.Status))
}
