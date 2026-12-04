# daftpunk

A local control plane for one operator's agentic software delivery. It runs on your own machine,
between GitHub (through the `gh` command-line tool) and Claude Code (`claude`). It dispatches
Claude Code to work on tickets, reviews pull requests, and stops to ask you whenever a decision
needs a human.

## Status

All nine stages are built:

1. **Server.** The server only listens on the loopback address. Database migrations run at
   startup, and only one server can use a given database at a time.
2. **Settings, workers, and prompts.**
   - Your settings live in one Postgres row and take effect without a restart.
   - A worker is a configured Claude Code profile. Three come built in: `deep`, `builder`, and
     `light`.
   - Each agent's built-in prompt can be edited and reset to its default.
3. **Claude Code runner.**
   - Every run's progress is tracked while it is live.
   - A limit caps how many runs happen at once, across the whole server.
   - New runs wait once any plan window reaches 80% of its limit, or while the account is using
     overage.
4. **Code review.** You queue a pull request and daftpunk reviews it with Claude Code.
   - Each review reads the full diff and the whole existing discussion, then runs read-only in a
     temporary worktree at the pull request's head commit. The worktree is removed afterwards.
   - The verdict comes from the findings alone: any P0 or P1 finding requests changes.
   - Reviews are dry runs by default and post nothing. Posting also needs the `review.publish`
     setting turned on. Anything posted appears under your own GitHub name.
   - A failed attempt is retried after 30 seconds, 2 minutes, and 10 minutes. A post that GitHub
     rejects, or whose outcome is unknown, is never repeated; the review is marked as needing
     your attention.
   - Three watchers can queue reviews and collect feedback for you. Each has its own switch in
     settings, all off by default, and none of them posts anything:
     - `review.intake` picks up pull requests that request your review, directly or through
       your teams. Each request on GitHub is reviewed once; asking again on GitHub queues a new
       review. Reviews it queues are dry runs unless you turn `review.intake.dryRun` off, and
       requests older than 7 days are skipped.
     - `review.reReview` reviews a pull request again when new commits have stopped arriving
       for 30 minutes, or when someone dismisses the review daftpunk posted.
     - `feedback.watch` lists new reviews on your own open pull requests.

5. **Sessions.** A collector indexes your Claude Code transcripts under `~/.claude/projects`,
   including subagent transcripts. It runs every ten seconds and only ever reads.
   - Each session records its origin (interactive, automation, dispatched by daftpunk, or
     subagent), folder, repository, branch, model, token totals, counts, times, and your own
     prompts. Assistant text, reasoning, and tool input and output stay in the transcript; only
     its path is kept.
   - Sessions are linked to pull requests and issues found in your prompts (addresses and
     `owner/repo#number`), to an issue number at the start of the branch name, and to pull
     requests Claude Code recorded creating. You can add your own links too; those, and links
     to daftpunk's own runs, are marked as not inferred.
   - Counters only grow, and a session's origin never moves back, so a dispatched session is
     never relabelled as interactive.

6. **Live updates and the web application.**
   - Database triggers announce each committed change by topic (reviews, runs, sessions,
     feedback, settings); changes that touch only timestamps are ignored. The server merges
     them and sends topic names, never data, to browsers on one server-sent event stream.
   - An overview endpoint feeds a tray shown on every page: what is in flight, what is waiting,
     and what needs your attention. Queued reviews count as waiting, not active, and recent
     transcript activity is never treated as live work.
   - The web application (React, TypeScript, Vite, TanStack Query, Tailwind, Radix) has the
     shell, the tray, a header with capacity and plan usage, and the code review list and
     detail pages. It holds one event connection and refetches only what a topic changed, so
     nothing polls, and a refresh never clears text you are typing. Other pages arrive with
     their stages.

7. **GitHub Issues and Projects sync, read-only.** You choose GitHub Projects to follow on the
   settings page (stored in `github.projects`). Each is read every minute and becomes a project
   with dispatch off. Nothing is written to GitHub.
   - Every issue on a followed project becomes a ticket with its title, body, assignees, labels,
     project field values, parent issue, and GitHub's blocked-by relationships. Draft items are
     listed too but are never dispatched. Pull requests on the board are not tickets.
   - The ticket's state comes from the Status field, by option name: to-do and backlog names
     are draft, in-progress names are executing, names containing review, QA, or verify are
     awaiting validation, and done names are closed. A closed issue is always closed. You can
     correct the mapping for each option per project; names that match nothing are flagged.
   - Priority comes from a Priority field (`0`, `P1 - high`, `Urgent`, and so on), then from
     labels such as `P1`, and defaults to P2. The type comes from the issue type, then from
     labels such as `bug` and `spike`, and defaults to task.
   - A ticket's state changes only when GitHub's Status or open-or-closed state differs from
     what the previous read saw, so a value daftpunk wrote itself (from stage 9) never moves a
     ticket back. Unchanged items are not rewritten, and items that leave the project are
     marked as removed rather than deleted.

Before building a later stage, read its section in `docs/design-rules.md`.

8. **Tickets and workflows** (first of three parts of stage 8).
   - Every ticket state change goes through one guarded state machine and is recorded in the
     ticket's history. Every route to closed (closing it yourself, finishing its workflow, the
     issue closing on GitHub, or a mapping correction) records the same closed event, and
     closing cancels a workflow in progress.
   - A workflow is an ordered list of phases: agent (a worker runs a task type), gate (GitHub
     checks, your approval, a webhook, or an HTTP check), external, and action (merging). A
     phase can go back to an earlier one when it fails, a set number of times, then waits for
     you. Seven templates ship: Implement, Standard, Fast Track, Full Pipeline, Subticket,
     Triage, and Generic Task. Editing a workflow adds a version, and tickets keep the one they
     pinned.
   - On a ticket you attach a workflow, start it, approve steps that ask for approval, retry a
     failed step, close it, or reopen it. Starting, claiming a step, and approving all use one
     dependency check, and a blocker not confirmed closed counts as open. Approvals are
     refused for a ticket that has not started and for a step that is not current. Every step
     is safe to repeat.
   - Each ticket also keeps a contract (objective, success criteria, acceptance test, context)
     and can join a work stream. Edits change only the fields sent.
   - The tray lists running steps as in flight, ready steps as waiting, and failed steps and
     approvals as needing attention.

   **The dispatcher** (second of three parts of stage 8). Workers never push: their environment
   blocks pushing and `gh`, and they commit on the ticket branch. daftpunk itself publishes and
   merges, each behind its own switch, both off by default.
   - Nothing runs for a project until you turn its dispatch switch on (Settings, GitHub Projects).
     `dispatch.paused` stops new workers, and `dispatch.concurrency` (2) caps how many run at once.
   - The dispatcher reacts to ticket changes and checks every minute. It claims a ready agent
     phase by compare-and-swap, after the shared dependency check, and holds a Redis lease on the
     ticket that the worker renews; a failed renewal stops the worker.
   - Each ticket gets a worktree at `<code root>/<repo>-worktrees/<issue>-<slug>-<random>` on its
     own branch, cut from a freshly fetched base, never your checkout's HEAD. An existing branch
     is never taken over. When the ticket closes, the worktree is removed if it is clean and
     daftpunk owns it, and the branch is deleted only if nothing on it is unpushed.
   - A worktree starts without the repository's dependencies installed, unless you set a setup
     command for the repository. `dispatch.setupCommands` maps `owner/repo` to a command and its
     arguments, for example `{"woflowinc/radiohead": ["pnpm", "install", "--frozen-lockfile"]}`.
     daftpunk runs it once, in the new worktree, in the server's own environment (not the
     worker's blocked one), within `dispatch.setupMinutes` (10). It never runs on a reused
     worktree, and with no entry nothing runs. If it fails, the worktree is removed, the phase
     goes back in the queue with the command's last lines of output as the reason, and the next
     attempt starts a fresh worktree. The ticket history shows whether setup ran, how long it took,
     and whether it succeeded. Installed packages are ignored by git, so they do not count as
     uncommitted changes.
   - Before a worker starts, daftpunk brings the worktree up to date with the ticket's branch on
     GitHub, so a rework builds on commits added there (a suggestion applied in review, the
     "Update branch" button, a teammate's push). When it cannot, because the commits conflict or
     an earlier run left uncommitted changes, the worker's brief says so and tells it to rebase
     onto the already fetched commit first.
   - A worker gets a credential valid for one hour, bound to one ticket, role, and phase attempt,
     in a file only your user can read, deleted after the run. It reports only through the tools
     at `/mcp`: claim, start, log_step, renew_lease, submit, and escalate. Every call checks the
     credential and refuses an attempt that is no longer current.
   - Read-only workers (planners, investigators, validators) run in the default permission mode
     with only Read, Grep, Glob, and Bash; no worker gets a web tool. A read-only worker that
     leaves changes fails its phase.
   - A worker that stops without submitting is queued again; after `dispatch.maxExits` (3) such
     stops, the ticket asks you what to do. A worker's own question also waits for your answer,
     which you can give from the tray or the ticket page, and the answer goes into the next
     attempt's brief.

   **Delivery** (third part of stage 8).
   - `dispatch.publish`: when a worker submits commits, daftpunk pushes the branch and opens one
     pull request whose description closes the issue. An open pull request for the branch is
     reused, and a pull request GitHub says already exists counts as done.
   - Before pushing, daftpunk fetches the ticket's branch from GitHub and brings in any commits
     added there, the way `git pull --rebase` would: a fast-forward when only GitHub moved, a
     rebase of the worker's commits otherwise, or a merge when those commits include a merge
     commit. The push is always a plain fast-forward; daftpunk never force-pushes, so nothing
     added on GitHub is lost. When the commits conflict, nothing is pushed and the worker's submit
     is refused with the conflicting files and the commit to rebase onto, so the worker resolves
     it in the same run instead of the phase failing.
   - Gates are checked on every pass: GitHub checks on the pull request's head (failing checks
     follow the gate's on-failure jump), your approval, a signed inbound webhook, and an HTTP
     check that must answer 2xx. External phases call a URL once, wait for a signed callback, or
     poll until the system reports succeeded or failed.
   - `dispatch.merge`: for a validated ticket, the merge loop brings a pull request that is
     behind up to date, starts the conflict resolver when it conflicts (up to five runs, then it
     asks you), waits for its checks, and squash-merges pinned to the head that was checked.
   - A GitHub write that is refused changes nothing and is reported; a write or external call
     whose outcome is unknown fails its phase and is never repeated automatically, including
     after a restart.
   - Signed hooks arrive at `/hooks/attempts/<attempt>`, signed with HMAC-SHA256 under a secret
     that works for that attempt only; the ticket page shows the address and secret.

9. **Outbound sync** (first part of stage 9): filing new tickets.
   - Create a ticket in daftpunk with New ticket on the Tickets page. It stays local until you
     turn on `github.fileIssues` (Settings, GitHub Projects), then it is filed as an issue in its
     repository, with an Abstract, Components, Before, and After body, and added to the project,
     under your GitHub name.
   - Filing is safe to repeat: an issue already carrying the ticket's hidden marker is found
     instead of filed again, and adding to a project that already has the issue is a no-op.
     GitHub's explicit "temporary conflict, try again" answer is retried a few times; any other
     refusal or unknown outcome is shown on the ticket and waits for your Retry.
   - The filed issue keeps the same ticket. A ticket filed in the last ten minutes is not marked
     removed just because GitHub's project listing has not caught up yet.
   - Moving the Status field, commenting on submissions, closing issues, and writing dependencies
     are not built; each would get its own switch.

   **Command center** (second part of stage 9).
   - One planning conversation per followed project, on the Command center page. Each message
     starts a turn: a read-only planner reads the project's primary repository in a fresh
     detached workspace (removed afterwards) and plans through its own tools: list and read
     tickets, create and update tickets, and create and update work streams. It never
     implements, and the tickets it creates stay in daftpunk until filing is on.
   - One turn runs at a time per conversation. The planner's credential works only for its
     turn and only on its project's tickets and work streams.
   - Messages, and the planner's runs with the actions each took, are stored separately and
     returned together. A restart clears a turn that was running and says so in the
     conversation.

   **Status updates** (third part of stage 9).
   - The Status updates page previews a project's status update at any time, built from
     daftpunk's own data: what is done, merged, in review, open pull requests, in progress,
     blocked, feedback awaiting a response, new, and agent activity, since the last posted update
     (or the last week). It suggests a health value: at risk when anything is blocked, off track
     when nothing has moved for a week, otherwise on track.
   - Posting it to the GitHub Project needs `reports.postStatusUpdates` (Settings, off by
     default) and your click; you can pick another health and add a note. Each update carries a
     hidden marker, so a retry after an unknown outcome finds the posted update instead of
     posting it twice.
   - The weekly roundup is not built; it would get its own switch.

All nine stages are built.

## Requirements

- Go 1.25 or newer
- Docker, which runs Postgres and Redis
- `gh`, signed in with the `repo`, `read:org`, and `project` scopes (`read:project` is enough
  until stage 9 writes to projects). Older releases such as 2.16
  work. Repositories are cloned over HTTPS using `gh`'s own sign-in, so no SSH key is needed.
- `claude`, signed in

## Run it

```bash
cp .env.example .env   # then set DAFTPUNK_MCP_API_KEY
scripts/web.sh         # build the web application into web/dist (needs Node and npm)
scripts/dev.sh
```

Then open `http://localhost:8090`. While working on the web application, `npm run dev` in `web/`
serves it with live reloading on port 5173 and passes API calls to the server; set
`DAFTPUNK_URL` if the server is not on port 8090.

The server listens on `http://127.0.0.1:8090`. Postgres uses port 5439 and Redis uses 6389. If
something else already uses those ports, set `DAFTPUNK_ADDR`, `DAFTPUNK_PG_PORT`,
`DAFTPUNK_REDIS_PORT`, and the two connection URLs in `.env`. `.env.example` shows an example.

Review worktrees go next to your own checkouts, in `<repo>-worktrees` under `DAFTPUNK_CODE_ROOT`.
Daftpunk uses your checkout at `DAFTPUNK_CODE_ROOT/<repo>` when its origin is the same
repository. Otherwise it keeps its own clone under `DAFTPUNK_DATA_DIR/clones`.

`config/env.schema` lists every setting and its default. To see the values in effect, with
secrets masked, run:

```bash
scripts/with-env.sh --print
```

## Review a pull request

Queue a dry run, which posts nothing:

```bash
curl -X POST localhost:8090/api/v1/reviews \
  -H 'Content-Type: application/json' \
  -d '{"links":["https://github.com/OWNER/REPO/pull/NUMBER"]}'
```

Then read the result, including the findings, the recommended verdict, and what was withheld:

```bash
curl localhost:8090/api/v1/reviews/REVIEW_ID
```

`GET /api/v1/runs/RUN_ID` shows the Claude Code run behind it, with its token use and cost. Other
endpoints stop, resume, prioritize, and rerun a review; `api/openapi.yaml` lists them all.

The reviewer's instructions are the `review.code_reviewer` prompt. To replace them with your own,
send `PUT /api/v1/prompts/review.code_reviewer` with a JSON body of `{"body": "..."}`. To go back
to the default, send `DELETE` to the same path.

### Automatic intake

Turn a watcher on through settings, for example the feedback watcher, which only reads:

```bash
curl -X PATCH localhost:8090/api/v1/settings \
  -H 'Content-Type: application/json' -d '{"feedback": {"watch": true}}'
```

The watchers run every two minutes (`review.intake.pollSeconds`). `POST /api/v1/intake/run` runs
them at once and returns what each one did, and `GET /api/v1/intake` shows the last run.
`GET /api/v1/feedback?status=new` lists new feedback, and
`POST /api/v1/feedback/FEEDBACK_ID/acknowledge` clears an item.

## Sessions

```bash
curl 'localhost:8090/api/v1/sessions?repo=OWNER/REPO'
curl 'localhost:8090/api/v1/sessions?linked=OWNER/REPO%23NUMBER'
curl localhost:8090/api/v1/sessions/SESSION_ID
```

The list is most recently active first and leaves out subagent sessions unless you pass
`subagents=true`. A session's detail includes your prompts and its subagent sessions. To link a
session yourself, send `POST /api/v1/sessions/SESSION_ID/links` with `{"target": "OWNER/REPO#NUMBER"}`.
`GET /api/v1/collector` shows the collector's last pass. The first pass reads every transcript;
after that, each pass reads only lines added since the last one.

## Test

```bash
scripts/test.sh
```

This builds everything and runs every test. Tests use throwaway databases on ports 5449 and 6399,
and fake `claude`, `gh`, and `git` programs from `testdata/fakebin`. They never touch your real
data or GitHub, and use no Claude Code tokens. The fakes cannot catch every difference in the real
tools, so try a dry-run review against a real pull request after changing anything that calls
`gh` or `git`.

## Layout

| Path | Contents |
|---|---|
| `api/openapi.yaml` | The REST contract. The Go handlers are generated from it. |
| `cmd/daftpunk` | The server's entry point. |
| `docs/design-rules.md` | Rules for the stages not built yet, learned from bugs in a similar system. |
| `internal/` | The server's packages: startup, settings, prompts, harness, runs, review, and so on. |
| `migrations/` | Plain SQL schema files, applied in timestamp order. |
| `scripts/` | The configuration loader, the development runner, the web build, and the test runner. |
| `web/` | The web application. `src/api/schema.d.ts` is generated from `api/openapi.yaml`. |
| `testdata/fakebin/` | Fake `claude`, `gh`, and `git` programs used by the tests. |
