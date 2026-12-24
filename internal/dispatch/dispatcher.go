package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/activity"
	"github.com/madamkiwi/daftpunk/internal/gitx"
	"github.com/madamkiwi/daftpunk/internal/harness"
	"github.com/madamkiwi/daftpunk/internal/prompts"
	"github.com/madamkiwi/daftpunk/internal/roles"
	"github.com/madamkiwi/daftpunk/internal/runs"
	"github.com/madamkiwi/daftpunk/internal/settings"
	"github.com/madamkiwi/daftpunk/internal/tickets"
	"github.com/madamkiwi/daftpunk/internal/workflow"
)

type Dispatcher struct {
	Pool     *pgxpool.Pool
	Engine   *workflow.Engine
	Runs     *runs.Service
	Workers  *settings.Workers
	Settings *settings.Store
	Prompts  *prompts.Registry
	Git      *gitx.Manager
	Leases   *Leases
	Hub      *activity.Hub
	Key      func() []byte
	// MCPURL is the tool endpoint workers call, and MCPKey the server's API key for it.
	MCPURL, MCPKey string
	DataDir        string
	Log            *slog.Logger
	// GitHub reads pull requests and checks and merges; HTTP serves HTTP checks and external
	// phases; HookBase is where signed inbound hooks arrive.
	GitHub   GitHub
	HTTP     *http.Client
	HookBase string

	mu      sync.Mutex
	running map[string]Running // by phase attempt
	// stops cancels a running attempt's process, by phase attempt.
	stops map[string]context.CancelCauseFunc
	// required caches each base branch's required checks for requiredTTL.
	reqMu    sync.Mutex
	required map[string]requiredChecks
	last     Pass
	// ruleNotes holds the last label-rule refusal logged per ticket (see warnOnce).
	ruleNotes map[string]string
	stop      context.CancelFunc
	wg        sync.WaitGroup
	kick      chan struct{}
}

// Running is one live worker.
type Running struct {
	TicketID  string    `json:"ticketId"`
	AttemptID string    `json:"attemptId"`
	Phase     string    `json:"phase"`
	TaskType  string    `json:"taskType"`
	StartedAt time.Time `json:"startedAt"`
}

// Pass summarises the last reconcile.
type Pass struct {
	At      *time.Time `json:"at"`
	Started int        `json:"started"`
	Ready   int        `json:"ready"`
	Skipped string     `json:"skipped"`
	Removed int        `json:"worktreesRemoved"`
	Checked int        `json:"phasesMoved"`
	// RuleStarted counts tickets a project's label rule attached and started on this pass.
	RuleStarted int    `json:"ruleStarted"`
	Error       string `json:"error"`
	Capacity    int    `json:"capacity"`
}

func (d *Dispatcher) log() *slog.Logger {
	if d.Log == nil {
		return slog.Default()
	}
	return d.Log
}

func (d *Dispatcher) init() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.running == nil {
		d.running = map[string]Running{}
		d.stops = map[string]context.CancelCauseFunc{}
		d.kick = make(chan struct{}, 1)
	}
}

// Start reconciles on every ticket or settings event and once a minute.
func (d *Dispatcher) Start(parent context.Context) {
	d.init()
	ctx, cancel := context.WithCancel(parent)
	d.stop = cancel
	var events <-chan []string
	unsubscribe := func() {}
	if d.Hub != nil {
		events, unsubscribe = d.Hub.Subscribe()
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer unsubscribe()
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			d.Reconcile(ctx)
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			case <-d.kick:
			case topics, ok := <-events:
				if !ok {
					events = nil
					continue
				}
				if !hasTopic(topics, "tickets", "settings") {
					continue
				}
			}
		}
	}()
}

func hasTopic(topics []string, want ...string) bool {
	for _, t := range topics {
		for _, w := range want {
			if t == w {
				return true
			}
		}
	}
	return false
}

// Kick asks for a reconcile now.
func (d *Dispatcher) Kick() {
	d.init()
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// Stop cancels running workers and waits for them to wind down.
func (d *Dispatcher) Stop() {
	if d.stop != nil {
		d.stop()
	}
	d.wg.Wait()
}

// Status reports live workers and the last pass.
func (d *Dispatcher) Status() (Pass, []Running) {
	d.init()
	d.mu.Lock()
	defer d.mu.Unlock()
	list := make([]Running, 0, len(d.running))
	for _, r := range d.running {
		list = append(list, r)
	}
	return d.last, list
}

// errTicketClosed is the cause of a run stopped because its attempt was cancelled; errLeaseLost,
// of one stopped because its lease could not be renewed.
var (
	errTicketClosed = errors.New("the ticket was closed")
	errLeaseLost    = errors.New("the ticket lease was lost")
)

// setStop registers the function that stops an attempt's process, and returns how to forget it.
func (d *Dispatcher) setStop(attempt string, stop context.CancelCauseFunc) func() {
	d.init()
	d.mu.Lock()
	d.stops[attempt] = stop
	d.mu.Unlock()
	return func() {
		d.mu.Lock()
		delete(d.stops, attempt)
		d.mu.Unlock()
	}
}

// stopCancelled stops the process of every running attempt that is no longer current: it was
// cancelled, replaced, or its workflow is not in progress.
func (d *Dispatcher) stopCancelled(ctx context.Context) {
	d.mu.Lock()
	ids := make([]string, 0, len(d.stops))
	for id := range d.stops {
		ids = append(ids, id)
	}
	d.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	rows, err := d.Pool.Query(ctx, `SELECT a.id::text FROM phase_attempts a JOIN tickets t ON t.id = a.ticket_id
		WHERE a.id::text = ANY($1) AND (a.status = 'cancelled' OR t.phase_attempt_id IS DISTINCT FROM a.id
			OR t.workflow_status <> 'in_progress')`, ids)
	if err != nil {
		d.log().Warn("dispatch: could not look for cancelled attempts", "error", err)
		return
	}
	var gone []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			gone = append(gone, id)
		}
	}
	rows.Close()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, id := range gone {
		if stop := d.stops[id]; stop != nil {
			stop(errTicketClosed)
		}
	}
}

type candidate struct {
	ticket, attempt string
	phase           workflow.Phase
}

// Reconcile removes finished tickets' worktrees, applies the projects' label rules, and starts
// workers on ready agent phases, up to the dispatch concurrency.
func (d *Dispatcher) Reconcile(ctx context.Context) Pass {
	d.init()
	cur := d.Settings.Get().Dispatch
	now := time.Now()
	pass := Pass{At: &now, Capacity: cur.Concurrency}
	defer func() {
		d.mu.Lock()
		d.last = pass
		d.mu.Unlock()
	}()

	d.stopCancelled(ctx)
	removed, err := d.cleanup(ctx)
	pass.Removed = removed
	if err != nil {
		pass.Error = err.Error()
	}

	if d.GitHub != nil {
		moved, err := d.evaluate(ctx)
		pass.Checked = moved
		if err != nil {
			pass.Error = err.Error()
		}
	}

	// Label rules start work, so they wait while dispatch is paused.
	if !cur.Paused {
		started, err := d.applyLabelRules(ctx)
		pass.RuleStarted = started
		if err != nil {
			pass.Error = err.Error()
		}
	}

	cands, err := d.candidates(ctx)
	if err != nil {
		pass.Error = err.Error()
		return pass
	}
	pass.Ready = len(cands)
	if cur.Paused {
		pass.Skipped = "dispatch is paused"
		return pass
	}
	for _, c := range cands {
		d.mu.Lock()
		busy := len(d.running)
		_, already := d.running[c.attempt]
		d.mu.Unlock()
		if already {
			continue
		}
		if busy >= cur.Concurrency {
			pass.Skipped = "at dispatch capacity"
			break
		}
		if d.launch(ctx, c) {
			pass.Started++
		}
	}
	return pass
}

func (d *Dispatcher) candidates(ctx context.Context) ([]candidate, error) {
	rows, err := d.Pool.Query(ctx, `SELECT t.id::text, t.phase_attempt_id::text, t.current_phase, v.phases
		FROM tickets t JOIN projects p ON p.id = t.project_id JOIN workflow_versions v ON v.id = t.workflow_version_id
			JOIN phase_attempts a ON a.id = t.phase_attempt_id
		WHERE t.workflow_status = 'in_progress' AND t.phase_status = 'ready' AND t.phase_attempt_id IS NOT NULL
			AND (a.retry_at IS NULL OR a.retry_at <= now())
			AND t.kind = 'issue' AND t.removed_at IS NULL AND t.state <> 'closed'
			AND p.followed AND p.dispatch_enabled AND NOT p.closed
		ORDER BY t.priority, t.started_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []candidate
	for rows.Next() {
		var c candidate
		var key string
		var raw []byte
		if err := rows.Scan(&c.ticket, &c.attempt, &key, &raw); err != nil {
			return nil, err
		}
		var phases []workflow.Phase
		if err := json.Unmarshal(raw, &phases); err != nil {
			continue
		}
		for _, p := range phases {
			if p.Key == key && (p.Type == "agent" || isCommand(p)) {
				c.phase = p
				out = append(out, c)
			}
		}
	}
	return out, rows.Err()
}

// launch takes the lease and claims the phase, then runs the worker in the background. It
// returns false when the ticket could not be claimed.
func (d *Dispatcher) launch(ctx context.Context, c candidate) bool {
	ttl := time.Duration(d.Settings.Get().Dispatch.LeaseSeconds) * time.Second
	ok, err := d.Leases.Acquire(ctx, c.ticket, c.attempt, ttl)
	if err != nil || !ok {
		return false
	}
	if err := d.Engine.BeginProcess(ctx, c.ticket, c.attempt, tickets.SourceDispatcher); err != nil {
		_ = d.Leases.Release(context.WithoutCancel(ctx), c.ticket, c.attempt)
		if !errors.Is(err, tickets.ErrRefused) {
			d.log().Warn("dispatch: claim failed", "ticket", c.ticket, "error", err)
		}
		return false
	}
	kind := c.phase.TaskType
	if isCommand(c.phase) {
		kind = "command"
	}
	d.mu.Lock()
	d.running[c.attempt] = Running{TicketID: c.ticket, AttemptID: c.attempt, Phase: c.phase.Key, TaskType: kind,
		StartedAt: time.Now()}
	d.mu.Unlock()
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer func() {
			d.mu.Lock()
			delete(d.running, c.attempt)
			d.mu.Unlock()
			d.Kick()
		}()
		d.work(ctx, c, ttl)
	}()
	return true
}

// RoleFor maps a task type to its prompt role.
func RoleFor(taskType string) string {
	if r, ok := roleOverrides[taskType]; ok {
		return r
	}
	return "dispatch.task." + taskType
}

var (
	readOnlyTools = []string{"Read", "Grep", "Glob", "Bash"}
	writeTools    = []string{"Read", "Edit", "Write", "MultiEdit", "Grep", "Glob", "Bash", "TodoWrite"}
)

// toolsFor is the built-in tool list for a worker. A worker's own list is used when it has one,
// but web tools are always removed: workers read untrusted text, and a web tool could send data
// out (design rule R4).
func toolsFor(w settings.Worker, readOnly bool) []string {
	base := writeTools
	if readOnly {
		base = readOnlyTools
	}
	if w.Tools != nil {
		base = w.Tools
	}
	out := []string{}
	for _, t := range base {
		if t != "WebFetch" && t != "WebSearch" {
			out = append(out, t)
		}
	}
	return out
}

// DryRunEnv blocks pushing and gh for a worker: gh gets a token that GitHub refuses and an empty
// config folder, and git rewrites every push address to a scheme that cannot connect.
func DryRunEnv(dataDir string) []string {
	ghDir := filepath.Join(dataDir, "dry-run-gh")
	_ = os.MkdirAll(ghDir, 0o700)
	blocked := "daftpunk-dry-run-blocked://"
	return []string{
		"GH_TOKEN=daftpunk-dry-run-no-github-access",
		"GITHUB_TOKEN=daftpunk-dry-run-no-github-access",
		"GH_CONFIG_DIR=" + ghDir,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=4",
		"GIT_CONFIG_KEY_0=url." + blocked + ".pushInsteadOf", "GIT_CONFIG_VALUE_0=https://",
		"GIT_CONFIG_KEY_1=url." + blocked + ".pushInsteadOf", "GIT_CONFIG_VALUE_1=git@",
		"GIT_CONFIG_KEY_2=url." + blocked + ".pushInsteadOf", "GIT_CONFIG_VALUE_2=ssh://",
		"GIT_CONFIG_KEY_3=credential.helper", "GIT_CONFIG_VALUE_3=",
	}
}

func (d *Dispatcher) work(ctx context.Context, c candidate, ttl time.Duration) {
	bg := context.WithoutCancel(ctx)
	// The lease and the queue are kept until the process has ended: the flag is cleared first, and
	// the lease released after, so a restarted ticket cannot run beside the old process.
	defer func() {
		if err := d.Engine.ProcessEnded(bg, c.attempt); err != nil {
			d.log().Warn("dispatch: could not clear the running flag", "ticket", c.ticket, "error", err)
		}
		_ = d.Leases.Release(bg, c.ticket, c.attempt)
	}()
	if isCommand(c.phase) {
		d.runCommand(ctx, c, ttl)
		return
	}
	cur := d.Settings.Get()
	role := RoleFor(c.phase.TaskType)
	readOnly := roles.ReadOnly(role)

	requeue := func(why string) {
		if err := d.Engine.Requeue(bg, c.ticket, c.attempt, why, cur.Dispatch.MaxExits); err != nil {
			d.log().Warn("dispatch: requeue failed", "ticket", c.ticket, "error", err)
		}
	}

	wt, err := d.ensureWorktree(ctx, c.ticket)
	if err != nil {
		requeue("could not prepare the worktree: " + err.Error())
		return
	}
	worker, err := d.Workers.Resolve(ctx, cur, role, c.phase.WorkerID)
	if err != nil {
		// An explicit worker that is missing or disabled never falls back to another one.
		_ = d.Engine.Fail(bg, c.ticket, c.attempt, "worker selection: "+err.Error(), tickets.SourceDispatcher)
		return
	}
	b, err := loadBrief(ctx, d.Pool, c.ticket, c.phase)
	if err != nil {
		requeue("could not build the brief: " + err.Error())
		return
	}
	b.Branch, b.Base, b.BaseCommit, b.Worktree = wt.Branch, wt.Base, wt.BaseCommit, wt.Path
	b.SyncNote = d.syncBeforeWork(ctx, c.ticket, c.attempt, wt)
	if c.phase.TaskType == ConflictTask {
		var owner, repo string
		_ = d.Pool.QueryRow(ctx, `SELECT repo_owner, repo_name FROM tickets WHERE id::text = $1`, c.ticket).Scan(&owner, &repo)
		if b.MergeBase, err = d.Git.FetchBase(ctx, wt.Path, owner, repo, wt.Base); err != nil {
			requeue("could not fetch the latest base: " + err.Error())
			return
		}
	}
	sys, err := d.Prompts.Compose(ctx, roles.DispatchGeneric, worker.Instructions)
	if err == nil && role != roles.DispatchGeneric {
		var task string
		if task, err = d.Prompts.Current(ctx, role); err == nil {
			sys += "\n\n" + task
		}
	}
	if err != nil {
		requeue("could not build the prompt: " + err.Error())
		return
	}

	var project string
	_ = d.Pool.QueryRow(ctx, `SELECT project_id::text FROM tickets WHERE id::text = $1`, c.ticket).Scan(&project)
	token := Sign(d.Key(), Claims{Ticket: c.ticket, Project: project, Role: role, TaskType: c.phase.TaskType,
		Attempt: c.attempt, Expires: time.Now().Add(CredentialLife).Unix()})
	cfgPath, err := d.writeMCPConfig(c.attempt, token)
	if err != nil {
		requeue("could not write the worker credential: " + err.Error())
		return
	}
	defer func() { _ = os.Remove(cfgPath) }()

	mode := "acceptEdits"
	if readOnly {
		mode = "default" // plan mode would refuse daftpunk's own tools (design rule R4)
	}
	req := runs.ApplyWorker(harness.Request{Cwd: wt.Path, Prompt: b.prompt(readOnly), AppendSystemPrompt: sys,
		ReadOnly: readOnly, PermissionMode: mode, MCPConfig: cfgPath, Env: DryRunEnv(d.DataDir)}, worker, cur.Harness)
	req.Tools = toolsFor(worker, readOnly)
	req.AllowedTools = []string{"mcp__daftpunk__*", "Bash"}
	req.StrictMCP = true

	timed, stopTimer := context.WithTimeout(ctx, time.Duration(cur.Dispatch.RunMinutes)*time.Minute)
	defer stopTimer()
	runCtx, cancel := context.WithCancelCause(timed)
	defer cancel(nil)
	defer d.setStop(c.attempt, cancel)()
	stopHolding := d.holdLease(runCtx, cancel, c, ttl)

	subject := b.Ref
	runID, _, runErr := d.Runs.Execute(runCtx, runs.Spec{Kind: "dispatch", Subject: subject, Role: role, Worker: worker, Request: req})
	stopHolding()
	if runID != "" {
		_ = d.Engine.AttachRun(bg, c.attempt, runID)
	}

	stillRunning, _ := d.Engine.CurrentRunning(bg, c.ticket, c.attempt)
	if readOnly {
		if clean, err := d.Git.Clean(bg, wt.Path); err == nil && !clean {
			msg := "the read-only worker left uncommitted changes in " + wt.Path + "; the worktree is kept"
			if stillRunning {
				_ = d.Engine.Fail(bg, c.ticket, c.attempt, msg, tickets.SourceDispatcher)
				return
			}
			_ = tickets.Record(bg, d.Pool, c.ticket, "read_only_violation", "", "", tickets.SourceDispatcher,
				map[string]any{"attemptId": c.attempt, "message": msg})
		}
	}
	if !stillRunning {
		return // the worker submitted or escalated
	}
	why := "the worker exited without submitting"
	switch {
	case errors.Is(context.Cause(runCtx), errLeaseLost):
		why = "the ticket lease was lost"
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		why = fmt.Sprintf("the run hit its %d-minute limit", cur.Dispatch.RunMinutes)
	case ctx.Err() != nil:
		why = "the server stopped"
	case runErr != nil:
		why = "the run failed: " + clip(runErr.Error(), 300)
	}
	requeue(why)
}

// holdLease renews the ticket's lease until the returned function is called, which must be when the
// process has ended, not when runCtx ends, so the lease outlives a stop. That function waits for a
// renewal in progress, so the lease can be released after it. On each renewal it also checks that the
// attempt is still current, which catches a missed event: one that is not stops with errTicketClosed.
// A lease held by another attempt, or no answer from Redis for a whole ttl, stops the run with
// errLeaseLost.
func (d *Dispatcher) holdLease(runCtx context.Context, cancel context.CancelCauseFunc, c candidate, ttl time.Duration) func() {
	ended, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(ttl / 3)
		defer t.Stop()
		bg := context.WithoutCancel(runCtx)
		renewed := time.Now()
		for {
			select {
			case <-ended:
				return
			case <-t.C:
				retaken, err := d.Leases.Renew(bg, c.ticket, c.attempt, ttl)
				switch {
				case errors.Is(err, ErrLeaseLost) || err != nil && time.Since(renewed) >= ttl:
					d.log().Warn("dispatch: lease renewal failed; stopping the run", "ticket", c.ticket, "error", err)
					cancel(errLeaseLost)
					continue
				case err != nil:
					d.log().Warn("dispatch: lease renewal failed; trying again", "ticket", c.ticket, "error", err)
				default:
					renewed = time.Now()
					if retaken {
						d.log().Warn("dispatch: the lease was gone and was taken back; the computer may have slept, or Redis restarted", "ticket", c.ticket)
					}
				}
				if live, err := d.Engine.AttemptLive(bg, c.ticket, c.attempt); err == nil && !live {
					cancel(errTicketClosed)
				}
			}
		}
	}()
	return func() {
		close(ended)
		<-done
	}
}

// writeMCPConfig writes the worker's tool configuration, with its credential, outside any
// checkout, readable only by the server's user. It is deleted after the run.
func (d *Dispatcher) writeMCPConfig(attempt, token string) (string, error) {
	dir := filepath.Join(d.DataDir, "credentials")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	cfg := map[string]any{"mcpServers": map[string]any{"daftpunk": map[string]any{
		"type": "http", "url": d.MCPURL,
		"headers": map[string]string{"X-Daftpunk-Api-Key": d.MCPKey, "Authorization": "Bearer " + token},
	}}}
	b, _ := json.Marshal(cfg)
	path := filepath.Join(dir, "worker-"+attempt+".json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// syncBeforeWork brings the ticket branch up to date with its pull request branch on GitHub before
// a worker starts, so a rework builds on commits added there (a suggestion applied, the "Update
// branch" button, a teammate's fix) instead of on a stale copy. When that cannot be done without
// the worker, it returns a note for the brief. A network failure is only logged: the publisher
// syncs again before it pushes.
func (d *Dispatcher) syncBeforeWork(ctx context.Context, ticketID, attempt string, wt *gitx.BranchWorktree) string {
	var owner, repo string
	if err := d.Pool.QueryRow(ctx, `SELECT repo_owner, repo_name FROM tickets WHERE id::text = $1`, ticketID).Scan(&owner, &repo); err != nil {
		return ""
	}
	res, err := d.Git.SyncBranch(ctx, wt.Path, owner, repo, wt.Branch)
	rec := func(kind string, detail map[string]any) {
		detail["attemptId"], detail["branch"], detail["when"] = attempt, wt.Branch, "before the worker started"
		_ = tickets.Record(context.WithoutCancel(ctx), d.Pool, ticketID, kind, "", "", tickets.SourceDispatcher, detail)
	}
	var conflict *gitx.ConflictError
	switch {
	case errors.As(err, &conflict):
		rec("branch_sync_conflict", map[string]any{"remote": conflict.Remote, "files": conflict.Files})
		return fmt.Sprintf("The pull request branch on GitHub has commits this branch lacks, and they conflict with the commits here in %s. "+
			"They are already fetched as commit %s. Before anything else, run git rebase %s (git merge %s if the branch has a merge commit), "+
			"resolve the conflicts keeping both sides' intent, and never discard the commits from GitHub.",
			strings.Join(nonEmpty(conflict.Files, "the files git reports"), ", "), conflict.Remote, conflict.Remote, conflict.Remote)
	case errors.Is(err, gitx.ErrSyncDirty):
		rec("branch_sync_skipped", map[string]any{"remote": res.Remote, "reason": err.Error()})
		return fmt.Sprintf("The pull request branch on GitHub has commits this branch lacks, fetched as commit %s, but the working copy has uncommitted changes "+
			"from an earlier run, so daftpunk did not update it. Commit or discard those changes, then run git rebase %s before you start.", res.Remote, res.Remote)
	case err != nil:
		d.log().Warn("dispatch: could not check the remote branch", "ticket", ticketID, "error", err)
	case res.Action != "none":
		rec("branch_synced", map[string]any{"remote": res.Remote, "action": res.Action, "incoming": res.Incoming})
	}
	return ""
}

// ensureWorktree returns the ticket's worktree, creating it on a new branch the first time.
func (d *Dispatcher) ensureWorktree(ctx context.Context, ticketID string) (*gitx.BranchWorktree, error) {
	var wt gitx.BranchWorktree
	var id string
	err := d.Pool.QueryRow(ctx, `SELECT id::text, path, source, branch, base, base_commit, created_branch FROM ticket_worktrees
		WHERE ticket_id::text = $1 AND removed_at IS NULL`, ticketID).
		Scan(&id, &wt.Path, &wt.Source, &wt.Branch, &wt.Base, &wt.BaseCommit, &wt.CreatedBranch)
	switch {
	case err == nil:
		if _, statErr := os.Stat(wt.Path); statErr == nil {
			_, _ = d.Pool.Exec(ctx, `UPDATE ticket_worktrees SET preserved = '' WHERE id::text = $1`, id)
			return &wt, nil
		}
		_, _ = d.Pool.Exec(ctx, `UPDATE ticket_worktrees SET removed_at = now(), preserved = 'the folder was gone'
			WHERE id::text = $1`, id)
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, err
	}

	var owner, repo, title string
	var number int
	if err := d.Pool.QueryRow(ctx, `SELECT repo_owner, repo_name, coalesce(issue_number, 0), title FROM tickets WHERE id::text = $1`,
		ticketID).Scan(&owner, &repo, &number, &title); err != nil {
		return nil, err
	}
	base := d.Settings.Get().Delivery.BaseBranch
	if base == "" {
		if base, err = d.Git.DefaultBranch(ctx, owner, repo); err != nil {
			return nil, err
		}
	}
	created, err := d.Git.AddBranch(ctx, owner, repo, base, gitx.BranchName(number, title),
		fmt.Sprintf("ticket %s/%s#%d", owner, repo, number))
	if err != nil {
		return nil, err
	}
	if err := d.setupWorktree(ctx, ticketID, owner, repo, created); err != nil {
		return nil, err
	}
	if _, err := d.Pool.Exec(ctx, `INSERT INTO ticket_worktrees (ticket_id, repo_owner, repo_name, path, source, branch, base,
			base_commit, created_branch) VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)`,
		ticketID, owner, repo, created.Path, created.Source, created.Branch, created.Base, created.BaseCommit, created.CreatedBranch); err != nil {
		return nil, err
	}
	_, _ = d.Pool.Exec(ctx, `UPDATE tickets SET branch = $2 WHERE id::text = $1`, ticketID, created.Branch)
	return created, nil
}

// cleanup removes the worktrees of closed tickets. A dirty or unowned worktree, and a branch with
// unpushed commits, are kept, and the reason is recorded once.
func (d *Dispatcher) cleanup(ctx context.Context) (int, error) {
	rows, err := d.Pool.Query(ctx, `SELECT w.id::text, w.ticket_id::text, w.path, w.source, w.branch, w.base, w.base_commit, w.created_branch
		FROM ticket_worktrees w JOIN tickets t ON t.id = w.ticket_id
		WHERE w.removed_at IS NULL AND w.preserved = '' AND t.state = 'closed'`)
	if err != nil {
		return 0, err
	}
	type row struct {
		id, ticket string
		wt         gitx.BranchWorktree
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.ticket, &r.wt.Path, &r.wt.Source, &r.wt.Branch, &r.wt.Base, &r.wt.BaseCommit, &r.wt.CreatedBranch); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, r)
	}
	rows.Close()
	removed := 0
	for _, r := range list {
		d.mu.Lock()
		busy := false
		for _, run := range d.running {
			if run.TicketID == r.ticket {
				busy = true
			}
		}
		d.mu.Unlock()
		if busy {
			continue
		}
		kept, err := d.Git.RemoveBranch(ctx, &r.wt)
		if err != nil {
			_, _ = d.Pool.Exec(ctx, `UPDATE ticket_worktrees SET preserved = $2 WHERE id::text = $1`, r.id, clip(kept, 500))
			continue
		}
		removed++
		_, _ = d.Pool.Exec(ctx, `UPDATE ticket_worktrees SET removed_at = now(), preserved = $2 WHERE id::text = $1`, r.id, clip(kept, 500))
	}
	return removed, nil
}

// Recover handles attempts that were running when the server stopped. A worker's attempt, or a
// conflict resolver's, goes back in the queue, because its process died with the server. An
// external call or a merge that may have been in flight is failed instead, because repeating a
// write whose outcome is unknown is never automatic (design rule R9). The one exception is a
// command the operator marked safeToRepeat: it waits and runs again (see runCommand). Callbacks
// and polls keep waiting.
func Recover(ctx context.Context, pool *pgxpool.Pool, engine *workflow.Engine, maxExits int) (int, error) {
	rows, err := pool.Query(ctx, `SELECT t.id::text, a.id::text, t.current_phase, v.phases, coalesce(a.signals->>'resolving', ''), coalesce(a.signals->>'safeToRepeat', '')
		FROM phase_attempts a JOIN tickets t ON t.phase_attempt_id = a.id JOIN workflow_versions v ON v.id = t.workflow_version_id
		WHERE a.status = 'running'`)
	if err != nil {
		return 0, err
	}
	type item struct {
		ticket, attempt, resolving, safe string
		phase                            workflow.Phase
	}
	var items []item
	for rows.Next() {
		var it item
		var key string
		var raw []byte
		if err := rows.Scan(&it.ticket, &it.attempt, &key, &raw, &it.resolving, &it.safe); err != nil {
			rows.Close()
			return 0, err
		}
		var phases []workflow.Phase
		_ = json.Unmarshal(raw, &phases)
		for _, p := range phases {
			if p.Key == key {
				it.phase = p
			}
		}
		items = append(items, it)
	}
	rows.Close()
	// Their processes died with the server, so they no longer hold a queue.
	if _, err := pool.Exec(ctx, `UPDATE phase_attempts SET process_running = false WHERE process_running`); err != nil {
		return 0, err
	}
	const why = "the server restarted while this ran"
	for _, it := range items {
		var err error
		switch {
		case it.phase.Type == "agent", it.phase.Type == "action" && it.resolving == "true":
			err = engine.Requeue(ctx, it.ticket, it.attempt, why, maxExits)
		case it.phase.Type == "external" && it.phase.External != nil && it.phase.External.Mode != "call":
			continue
		case isCommand(it.phase) && it.safe == "true":
			// The attempt records that the command was safe when it started. An attempt with no
			// record is not safe, so this fails closed.
			_, err = engine.RetryLater(ctx, it.ticket, it.attempt, why, workflow.Failure{Kind: "server_stopped"}, retryWaits)
		default:
			err = engine.FailWith(ctx, it.ticket, it.attempt, why+"; its outcome is unknown, so it was not repeated. Check, then retry.",
				workflow.Failure{Kind: "server_stopped"}, tickets.SourceDispatcher)
		}
		if err != nil {
			return 0, err
		}
	}
	return len(items), nil
}

// HookURL is where an external system sends a signed webhook or callback for an attempt.
func (d *Dispatcher) HookURL(attempt string) string {
	return strings.TrimRight(d.HookBase, "/") + "/hooks/attempts/" + attempt
}
