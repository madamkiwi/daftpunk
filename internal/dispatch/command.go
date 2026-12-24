package dispatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/madamkiwi/daftpunk/internal/settings"
	"github.com/madamkiwi/daftpunk/internal/tickets"
	"github.com/madamkiwi/daftpunk/internal/workflow"
)

// commandOutput is how much of a command's output is kept: enough for a report the operator reads
// before approving, and short enough for a later worker's brief.
const commandOutput = 6000

// runCommand runs a run_command phase: the operator's command of that name, in the operator's own
// folder. A workflow only names a command, so neither a ticket nor a worker can change what runs.
// It runs once. A failure, a timeout, or a server stop fails the phase and nothing repeats it,
// because the command may have written something (design rule R9).
func (d *Dispatcher) runCommand(ctx context.Context, c candidate, ttl time.Duration) {
	bg := context.WithoutCancel(ctx)
	var kind workflow.Failure
	fail := func(why string) {
		if err := d.Engine.FailWith(bg, c.ticket, c.attempt, why, kind, tickets.SourceDispatcher); err != nil {
			d.log().Warn("dispatch: could not record a failed command", "ticket", c.ticket, "error", err)
		}
	}
	name := c.phase.Command
	cfg, ok := d.Settings.Get().Dispatch.Commands[name]
	if !ok {
		fail(fmt.Sprintf("no command named %q is set in dispatch.commands", name))
		return
	}
	var owner, repo, ref string
	if err := d.Pool.QueryRow(ctx, `SELECT repo_owner, repo_name, repo_owner || '/' || repo_name || '#' || coalesce(issue_number, 0)
		FROM tickets WHERE id::text = $1`, c.ticket).Scan(&owner, &repo, &ref); err != nil {
		fail("could not read the ticket: " + err.Error())
		return
	}
	if !strings.EqualFold(cfg.Repo, owner+"/"+repo) {
		fail(fmt.Sprintf("the command %q is set for %s, not for %s/%s", name, cfg.Repo, owner, repo))
		return
	}
	wt, err := d.ensureWorktree(ctx, c.ticket)
	if err != nil {
		fail("could not prepare the worktree: " + err.Error())
		return
	}

	limit := time.Duration(cfg.Minutes) * time.Minute
	if limit <= 0 {
		limit = settings.DefaultCommandMinutes * time.Minute
	}
	timed, stopTimer := context.WithTimeout(ctx, limit)
	defer stopTimer()
	runCtx, cancel := context.WithCancelCause(timed)
	defer cancel(nil)
	defer d.setStop(c.attempt, cancel)()
	ended := make(chan struct{})
	d.holdLease(runCtx, cancel, c, ttl, ended)
	started := time.Now()
	out, killed, err := execCommand(runCtx, cfg.Dir, cfg.Command, commandEnv(os.Environ(), wt.Path, ref))
	close(ended)
	seconds := int(time.Since(started).Seconds())
	tail := lastText(out, commandOutput)
	if errors.Is(context.Cause(runCtx), errTicketClosed) && killed {
		// Closing the ticket stopped it. The attempt is cancelled, so the engine would refuse a
		// result; the history says what happened instead.
		_ = tickets.Record(bg, d.Pool, c.ticket, "command_stopped", "", "", tickets.SourceDispatcher, map[string]any{
			"phase": c.phase.Key, "attemptId": c.attempt, "command": name, "seconds": seconds, "output": tail,
			"message": fmt.Sprintf("The ticket was closed, so the command %q was stopped after %ds. It may have written something before it stopped.", name, seconds)})
		return
	}
	_ = tickets.Record(bg, d.Pool, c.ticket, "command_run", "", "", tickets.SourceDispatcher, map[string]any{
		"phase": c.phase.Key, "attemptId": c.attempt, "command": name, "ok": err == nil, "seconds": seconds})
	if err == nil {
		if err := d.Engine.Succeed(bg, c.ticket, c.attempt, map[string]any{"command": name, "seconds": seconds, "output": tail},
			tickets.SourceDispatcher); err != nil {
			d.log().Warn("dispatch: could not record a finished command", "ticket", c.ticket, "error", err)
		}
		return
	}
	why := fmt.Sprintf("the command %q failed (%s)", name, err)
	kind = workflow.Failure{Kind: "exit"}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		kind.Code = exit.ExitCode()
	}
	{
		switch {
		case errors.Is(context.Cause(runCtx), errLeaseLost):
			kind = workflow.Failure{Kind: "lease_lost"}
			why = fmt.Sprintf("the ticket lease was lost while the command %q ran, so it was stopped. Check what it did, then retry", name)
		case ctx.Err() != nil:
			kind = workflow.Failure{Kind: "server_stopped"}
			why = fmt.Sprintf("the server stopped while the command %q ran. Check what it did, then retry", name)
		case errors.Is(runCtx.Err(), context.DeadlineExceeded):
			kind = workflow.Failure{Kind: "timeout"}
			why = fmt.Sprintf("the command %q ran past its %s limit and was stopped. Check what it did, then retry", name, limit)
		}
	}
	if tail != "" {
		why += ":\n" + tail
	}
	fail(why)
}

// commandEnv is the server's environment without daftpunk's own settings, which hold its database
// address and API key, plus where the ticket's worktree is.
func commandEnv(environ []string, worktree, ref string) []string {
	out := make([]string, 0, len(environ)+2)
	for _, kv := range environ {
		if !strings.HasPrefix(kv, "DAFTPUNK_") {
			out = append(out, kv)
		}
	}
	return append(out, "DAFTPUNK_WORKTREE="+worktree, "DAFTPUNK_TICKET="+ref)
}

// execCommand runs argv in dir and returns its combined output. When ctx ends, the whole process
// group is stopped, so a script's children do not outlive it.
// killed is true only when the group was signalled by the cancel, so a command that ended on its
// own just as the context ended is not reported as stopped.
func execCommand(ctx context.Context, dir string, argv, env []string) (out string, killed bool, err error) {
	if len(argv) == 0 {
		return "", false, errors.New("the command is empty")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var sent atomic.Bool
	cmd.Cancel = func() error {
		switch err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); {
		case err == nil:
			sent.Store(true)
			return nil
		case errors.Is(err, syscall.ESRCH):
			return os.ErrProcessDone
		default:
			return err
		}
	}
	cmd.WaitDelay = 5 * time.Second
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err = cmd.Run()
	return buf.String(), sent.Load(), err
}

// lastText is the end of s, whole lines only, in at most limit bytes.
func lastText(s string, limit int) string {
	s = strings.TrimSpace(strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "?"))
	if len(s) <= limit {
		return s
	}
	s = s[len(s)-limit:]
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return "…\n" + strings.ToValidUTF8(s, "")
}

// isCommand reports whether the dispatcher runs the phase as an operator's command.
func isCommand(p workflow.Phase) bool { return p.Type == "action" && p.Action == "run_command" }
