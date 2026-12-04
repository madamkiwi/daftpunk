package dispatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/madamkiwi/daftpunk/internal/gitx"
	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// setupCommand returns the operator's setup command for owner/repo, matched without regard to
// case, or nil when none is set.
func setupCommand(cmds map[string][]string, owner, repo string) []string {
	for k, v := range cmds {
		if strings.EqualFold(k, owner+"/"+repo) && len(v) > 0 {
			return v
		}
	}
	return nil
}

// setupWorktree runs the repository's setup command, if the operator set one, in a worktree that
// was just created. ensureWorktree calls it only on creation, before the worktree is recorded, so
// a reused worktree never runs it again. It runs in the server's own environment, not the
// worker's dry-run one, and its outcome is recorded as a ticket event. On failure the worktree is
// removed, so the next attempt starts again from a fresh one; when it cannot be removed (it has
// files git does not ignore), the error says where it was kept.
func (d *Dispatcher) setupWorktree(ctx context.Context, ticketID, owner, repo string, wt *gitx.BranchWorktree) error {
	cfg := d.Settings.Get().Dispatch
	argv := setupCommand(cfg.SetupCommands, owner, repo)
	if argv == nil {
		return nil
	}
	started := time.Now()
	out, err := runSetup(ctx, wt.Path, argv, time.Duration(cfg.SetupMinutes)*time.Minute)
	detail := map[string]any{"command": strings.Join(argv, " "), "milliseconds": time.Since(started).Milliseconds(), "ok": err == nil}
	if err == nil {
		_ = tickets.Record(context.WithoutCancel(ctx), d.Pool, ticketID, "worktree_setup", "", "", tickets.SourceDispatcher, detail)
		return nil
	}
	tail := lastLines(out, 15)
	detail["error"], detail["output"] = err.Error(), tail
	_ = tickets.Record(context.WithoutCancel(ctx), d.Pool, ticketID, "worktree_setup", "", "", tickets.SourceDispatcher, detail)

	msg := fmt.Sprintf("the setup command %q failed (%s)", detail["command"], err)
	if tail != "" {
		msg += ":\n" + tail
	}
	if kept, rmErr := d.Git.RemoveBranch(context.WithoutCancel(ctx), wt); rmErr != nil || kept != "" {
		if rmErr != nil {
			kept = rmErr.Error()
		}
		msg += "\nThe worktree was kept at " + wt.Path + ": " + kept
	}
	return errors.New(msg)
}

// runSetup runs argv in dir with the server's environment and returns its combined output.
func runSetup(ctx context.Context, dir string, argv []string, limit time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, os.Environ()
	cmd.WaitDelay = 5 * time.Second
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("it ran past its %s limit", limit)
	}
	return buf.String(), err
}

// lastLines is the last n non-empty lines of s, clipped to a readable length.
func lastLines(s string, n int) string {
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, strings.TrimRight(l, " \r"))
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > 1500 {
		out = "…" + out[len(out)-1500:]
	}
	return out
}
