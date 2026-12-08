package dispatch

import (
	"context"
	"sort"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// checksRerunEvent records that the dispatcher ran a head's cancelled checks again.
const checksRerunEvent = "checks_rerun"

// rerunCancelled runs the failed jobs of every GitHub Actions run that has a cancelled check on
// the pull request's head, at most once per head, and returns the names of the cancelled checks it
// ran again. A job that was cancelled before it finished, for example because a runner went away,
// is not a verdict on the code, and a worker can neither fix it nor run it again, so sending the
// ticket back to the worker would only spend one of its retries.
//
// It returns nothing, so the caller treats the failure as usual, when no check was cancelled, when
// this head was already run again (a check cancelled twice is reported to the worker), or when
// GitHub refuses the rerun. Running the failed jobs again also runs the jobs that depend on them,
// such as a summary check that failed only because a job it waits for was cancelled.
func (d *Dispatcher) rerunCancelled(ctx context.Context, s step, pr *ghcli.PullRequest, cancelled []ghcli.Check) ([]string, error) {
	runs := map[int64][]string{}
	for _, c := range cancelled {
		if c.RunID != 0 {
			runs[c.RunID] = append(runs[c.RunID], c.Name)
		}
	}
	if len(runs) == 0 {
		return nil, nil
	}
	var done bool
	if err := d.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ticket_events WHERE ticket_id::text = $1 AND kind = $2
		AND detail->>'head' = $3)`, s.ticket, checksRerunEvent, pr.Head.SHA).Scan(&done); err != nil || done {
		return nil, err
	}
	ids := make([]int64, 0, len(runs))
	for id := range runs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var started []int64
	var names []string
	for _, id := range ids {
		if err := d.GitHub.RerunFailedJobs(ctx, s.owner, s.repo, id); err != nil {
			d.log().Warn("dispatch: running cancelled checks again failed", "ticket", s.ticket, "run", id, "error", err)
			continue
		}
		started = append(started, id)
		names = append(names, runs[id]...)
	}
	if len(started) == 0 {
		return nil, nil
	}
	sort.Strings(names)
	return names, tickets.Record(ctx, d.Pool, s.ticket, checksRerunEvent, "", "", tickets.SourceDispatcher,
		map[string]any{"head": pr.Head.SHA, "checks": names, "runs": started})
}
