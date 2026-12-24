# Design rules for the later stages

These rules come from bugs found and fixed in a similar control plane that dispatches Claude Code
workers against an issue tracker. That system used Linear for issues; daftpunk uses GitHub Issues
and Projects, so each rule below is restated for GitHub. Each one names the stage it belongs to and
what goes wrong without it.

Read the rules for a stage before building it, and turn each one into a test in that stage.

## Code review (stage 4, already built)

### R1. A submission GitHub rejects is not reviewed again

**Status:** done. A rejected submission now marks the review `needs_attention` with GitHub's
message and keeps its findings; nothing is retried automatically, and the operator can rerun it
(`TestRejectedSubmissionWaitsForOperator`).

**Problem it fixed:** a rejection is deterministic, but the normal retry schedule ran the entire
review again, Claude Code included, up to three more times before failing.

**Rule:** after a rejection, stop and let the operator decide. If a retry is ever wanted, retry
only the post from the stored findings, never the Claude Code run.

## Tickets and the dispatcher

### R2. Leaving a field out of an update never clears it

**Problem:** a ticket update endpoint treated a missing `dependsOn` field as an empty list, so any
update that did not mention dependencies, such as a title change, silently removed them all.

**Rule:** every update request changes only the fields it sends. An empty list clears a list; a
missing field leaves it alone. This matches how operator settings are already merged. Each update
endpoint gets a test that sends one unrelated field and checks that the others are unchanged.

### R3. Every path that starts work shares one dependency check

**Problem:** one path that starts work checked that every dependency was closed, but a second path
(starting a ticket whose first workflow step was ready) did not. Tickets started before the work
they depended on was done.

**Rule:**
- One function decides whether a ticket's dependencies are all closed. Every path that starts a
  worker or asks the operator to approve a step calls it.
- A dependency that cannot be found, or a failed lookup, counts as still open. Work never starts on
  a dependency that was not confirmed closed.
- "Closed" means the same thing as in the guard that lets a worker claim a ticket, so a worker is
  never started only to have its claim refused.

### R4. Read-only workers that use daftpunk's tools do not run in plan mode

**Today:** read-only runs use `--permission-mode plan` (`internal/harness/claude.go`). That works for
reviews, which use no MCP tools.

**Problem:** plan mode refuses MCP tools even when they are pre-approved, so a planner or
investigator could never claim a ticket, report progress, or submit through daftpunk's `/mcp`
endpoint.

**Rule:**
- Read-only workers that need `/mcp` run in the default permission mode.
- Their tools are limited with `--tools`, which removes every tool it does not name. Do not use
  `--disallowedTools` for this: it blocks only what it names, so any tool added later is allowed by
  default.
- They pre-approve `mcp__daftpunk__*` with `--allowedTools`, since a non-interactive run cannot
  answer a permission prompt.
- They never get `WebFetch` or `WebSearch`. Workers read untrusted text from GitHub, and a web tool
  would let instructions planted in an issue send data out.
- `Bash` can still write files, so read-only behaviour beyond the tool list rests on the role's
  instructions. Say so in the role prompt, and check the worktree is clean after a read-only run.
- The prompt keeps going in on stdin. List flags such as `--allowedTools` take every value up to the
  next flag, so a prompt passed as a trailing argument can be swallowed by them.

### R5. Removing a worktree deletes its branch only when nothing on it is unpushed

**Problem:** removing a ticket's worktree left its branch behind. The next attempt for the same
ticket then failed, because creating a worktree refuses to take over an existing branch.

**Rule:**
- When daftpunk removes a worktree it owns, it also deletes the branch it created for it, but only
  when every commit on that branch is already on the remote
  (`git rev-list --count <branch> --not --remotes` is 0).
- A branch with unpushed commits is kept, so a failed run's work is never lost.
- A branch daftpunk did not create is never taken over or deleted.
- Review worktrees are detached and have no branch, so this applies only to ticket worktrees.

### R6. Every way a ticket closes emits the same event

**Problem:** closing a ticket by finishing its workflow published no "closed" event, so the issue
tracker never moved the issue to done.

**Rule:** a direct close, a finished workflow, and any other route to the closed state all emit
the one ticket-closed event. In daftpunk, that event is what closes the GitHub issue and sets its
Project status. Test each route to closed and check the event was emitted.

### R7. Approvals are refused for steps that have not started

**Problem:**
- An approval recorded while a ticket was still waiting on its dependencies was honoured later, when
  the step really began. A step only a person should do was marked done without anyone doing it.
- The overview offered those waiting steps as approvals, which invited the early click.

**Rule:**
- Refuse to approve a step on a ticket that has not started (a draft with open dependencies), with
  a message saying what it is waiting for.
- The overview tray leaves out tickets still waiting on dependencies, and tickets in closed
  projects.
- A reopened ticket whose workflow finished may have a workflow attached again. Completed steps
  block a new attach only while that workflow is still in progress.
- Check whether a workflow may be attached, and attach it, in one transaction that locks the
  ticket, so a step cannot start running in between.

## GitHub sync

### R8. Daftpunk's own writes are not read back as changes

**Problem:** the system pushed a status to the tracker, then moved the ticket on. The next poll read
back the status it had pushed itself, treated it as a change made in the tracker, and pulled the
ticket backwards.

On GitHub this risk is higher: daftpunk writes as the operator, so the author of a change cannot
tell daftpunk's writes from the operator's.

**Rule:**
- After every write to an issue's state or a Project field, record the value daftpunk wrote.
- An incoming value applies only when it differs from the last recorded value.
- A real change made on GitHub then applies when it moves the ticket forward, or when the kind of
  state changed (for example the issue was closed or reopened). A stale value never pulls
  daftpunk's progress backwards.
- Test: push a status, advance the ticket, poll the same status back, and check nothing changed.

### R9. Multi-step writes are safe to repeat, and invalid requests are not retried

**Problem:** an outbound step linked a pull request and then posted a comment. The comment was
rejected, and each retry ran the link step again, got "already linked" as an error, and looped
every few seconds without reaching the comment again.

**Rule:**
- Every step of a multi-step write is safe to repeat. "Already done" counts as success, for example
  a pull request that already closes the issue, or a label already applied.
- GitHub has no client-supplied ID for comments. Each comment daftpunk posts carries a hidden marker
  (an HTML comment holding a stable key), and daftpunk looks for that marker before posting.
- A request GitHub rejects as invalid is recorded once and not retried.
- A write whose outcome is unknown is never repeated automatically. It goes to "needs attention",
  as review posts already do. The one exception is an operator's command marked `safeToRepeat`:
  the operator has stated that running it twice does no harm, so it may run again, 3 times at most.
