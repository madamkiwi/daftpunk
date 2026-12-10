package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/roles"
	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// MaxConflictRuns is how many conflict resolver runs a merge phase gets before it asks the
// operator.
const MaxConflictRuns = 5

// merge is the merge loop for one validated ticket: check the pull request, bring it up to date
// with its base when it is behind, start the conflict resolver when it conflicts, wait for its
// checks, then squash-merge pinned to the head that was checked. Each pass does at most one write.
func (d *Dispatcher) merge(ctx context.Context, s step) (bool, error) {
	if s.status != "ready" {
		return false, nil
	}
	note := func(msg string) (bool, error) { return false, d.Engine.Note(ctx, s.ticket, s.attempt, msg) }
	// The pull request is read even when merging is off: a person may have merged it, and a check
	// may have failed after the gate passed, and both must move the ticket.
	pr, failing, pending, cancelled, reason, err := d.checkPR(ctx, s, nil)
	if err != nil {
		return false, err
	}
	if reason != "" {
		return note(reason)
	}
	switch {
	case pr.Merged:
		// Already done counts as success, for example after a merge whose answer was lost.
		return d.claimThen(ctx, s, func() error {
			return d.Engine.Succeed(ctx, s.ticket, s.attempt, map[string]any{"merged": true, "pullRequest": pr.HTMLURL,
				"head": pr.Head.SHA}, tickets.SourceDispatcher)
		})
	case pr.State == "closed":
		return d.claimThen(ctx, s, func() error {
			return d.Engine.Fail(ctx, s.ticket, s.attempt, "the pull request was closed without merging", tickets.SourceDispatcher)
		})
	case pr.Draft:
		return note("the pull request is a draft")
	}
	// Review-bot checks the gate passed over on this head stay passed over here, or the ticket would
	// bounce between the gate and this phase. GitHub still refuses the merge if its rules need them.
	if failing, err = d.withoutWaivedChecks(ctx, s.ticket, pr.Head.SHA, failing); err != nil {
		return false, err
	}
	if len(failing) > 0 {
		if rerun, err := d.rerunCancelled(ctx, s, pr, cancelled); err != nil || len(rerun) > 0 {
			if err != nil {
				return false, err
			}
			return note("running cancelled checks again: " + strings.Join(rerun, ", "))
		}
		return d.checksFailedAfterGate(ctx, s, pr, failing)
	}
	if !d.Settings.Get().Dispatch.Merge {
		return note("merging is off (dispatch.merge); merge the pull request yourself or turn it on")
	}

	switch pr.MergeableState {
	case "dirty":
		return d.resolveConflicts(ctx, s)
	case "behind":
		err := d.GitHub.UpdateBranch(ctx, s.owner, s.repo, *s.prNumber, pr.Head.SHA)
		if err == nil {
			_ = tickets.Record(ctx, d.Pool, s.ticket, "branch_updated", "", "", tickets.SourceDispatcher, map[string]any{"from": pr.Head.SHA})
			return note("brought the branch up to date with its base; waiting for checks on the new head")
		}
		return d.claimThen(ctx, s, func() error {
			return d.Engine.Fail(ctx, s.ticket, s.attempt, writeFailure("update the branch", err), tickets.SourceDispatcher)
		})
	case "unknown", "":
		return note("GitHub is still working out whether the pull request can merge")
	}
	if len(pending) > 0 {
		return note("waiting for checks: " + strings.Join(pending, ", "))
	}
	if pr.MergeableState == "blocked" {
		return note("GitHub blocks the merge (required reviews or branch rules)")
	}

	// Merge, pinned to the head whose checks just passed.
	if err := d.Engine.Begin(ctx, s.ticket, s.attempt, tickets.SourceDispatcher); err != nil {
		return false, nil
	}
	err = d.GitHub.MergePR(ctx, s.owner, s.repo, *s.prNumber, pr.Head.SHA, fmt.Sprintf("%s (#%d)", s.title, *s.prNumber))
	switch {
	case err == nil:
		_ = tickets.Record(ctx, d.Pool, s.ticket, "merged", "", "", tickets.SourceDispatcher, map[string]any{"pullRequest": pr.HTMLURL, "head": pr.Head.SHA})
		return true, d.Engine.Succeed(ctx, s.ticket, s.attempt, map[string]any{"merged": true, "pullRequest": pr.HTMLURL, "head": pr.Head.SHA},
			tickets.SourceDispatcher)
	case ghcli.Rejected(err):
		// The head moved, or GitHub will not merge right now. Nothing was written; check again.
		return false, d.Engine.Release(ctx, s.ticket, s.attempt, writeFailure("merge", err), tickets.SourceDispatcher)
	}
	return true, d.Engine.Fail(ctx, s.ticket, s.attempt, writeFailure("merge", err), tickets.SourceDispatcher)
}

// checksFailedAfterGate sends the ticket back to its continuous integration gate when a check
// fails after the gate passed (a slow check or a review bot that reported late). The gate then
// fails and loops back to the worker with the failing checks and any review comments. A workflow
// with no gate before merge fails the phase instead, as before.
func (d *Dispatcher) checksFailedAfterGate(ctx context.Context, s step, pr *ghcli.PullRequest, failing []string) (bool, error) {
	msg := "checks failed on " + shortSHA(pr.Head.SHA) + " after the gate passed: " + strings.Join(failing, ", ")
	return d.claimThen(ctx, s, func() error {
		err := d.Engine.RewindToChecks(ctx, s.ticket, s.attempt, msg, tickets.SourceDispatcher)
		var r *tickets.Refusal
		if errors.As(err, &r) {
			return d.Engine.Fail(ctx, s.ticket, s.attempt, msg, tickets.SourceDispatcher)
		}
		return err
	})
}

// claimThen claims a ready merge phase, then finishes it with fn.
func (d *Dispatcher) claimThen(ctx context.Context, s step, fn func() error) (bool, error) {
	if err := d.Engine.Begin(ctx, s.ticket, s.attempt, tickets.SourceDispatcher); err != nil {
		return false, nil
	}
	return true, fn()
}

// writeFailure explains a failed GitHub write: refused (nothing was written) or unknown (GitHub
// may have acted, so it is not repeated automatically; design rule R9).
func writeFailure(step string, err error) string {
	if ghcli.Rejected(err) {
		return fmt.Sprintf("GitHub refused to %s: %s", step, clip(err.Error(), 300))
	}
	return fmt.Sprintf("the outcome of %s is unknown, so it was not repeated; check GitHub, then retry: %s", step, clip(err.Error(), 300))
}

// resolveConflicts starts a conflict resolver worker on the merge phase, up to MaxConflictRuns
// times; after that the ticket asks the operator.
func (d *Dispatcher) resolveConflicts(ctx context.Context, s step) (bool, error) {
	if !d.Settings.Get().Dispatch.Publish {
		return false, d.Engine.Note(ctx, s.ticket, s.attempt, "the pull request conflicts with its base, and publishing is off, so a resolution cannot be pushed")
	}
	runs := 0
	if n, ok := s.signals["conflictRuns"].(float64); ok {
		runs = int(n)
	}
	if runs >= MaxConflictRuns {
		if err := d.Engine.Begin(ctx, s.ticket, s.attempt, tickets.SourceDispatcher); err != nil {
			return false, nil
		}
		return true, d.Engine.Escalate(ctx, s.ticket, s.attempt,
			fmt.Sprintf("The pull request still conflicts with its base after %d resolver runs. Resolve it yourself, or tell the next run what to keep.", runs),
			tickets.SourceDispatcher)
	}
	if _, err := d.Engine.Signal(ctx, s.ticket, s.attempt, "conflictRuns", runs+1); err != nil {
		return false, err
	}
	if _, err := d.Engine.Signal(ctx, s.ticket, s.attempt, "resolving", true); err != nil {
		return false, err
	}
	p := s.phase
	p.TaskType = ConflictTask
	p.Name = "Resolve conflicts"
	p.Goal = "Merge the latest base into the ticket branch, resolve the conflicts keeping both sides' intent, run the tests, and commit."
	return d.launch(ctx, candidate{ticket: s.ticket, attempt: s.attempt, phase: p}), nil
}

// roleOverrides maps task types whose prompt role is not dispatch.task.<type>.
var roleOverrides = map[string]string{"generic": roles.DispatchGeneric, ConflictTask: roles.ConflictResolver}
