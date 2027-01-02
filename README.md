# daftpunk

A control plane for one person's agentic software delivery. It runs on your own machine, between
GitHub and Claude Code, and keeps you in charge of every decision that matters.

## The problem

Running Claude Code on real work means juggling a lot by hand: which tickets to hand over, which
pull requests need a review, whether a worker is stuck, and what happened while you were away.
Agents are fast, but without a single place to supervise them you either babysit every run or
trust them with too much.

## What it does

- **Works your tickets.** Follow a GitHub Project and its issues become tickets. Each ticket
  follows a workflow (plan, implement, checks, your approval, merge) and gets its own branch and
  workspace, so work never touches your own checkout.
- **Reviews pull requests.** Queue a pull request, or let daftpunk pick up the ones that request
  your review, and Claude Code reviews the whole change and recommends a verdict.
- **Asks you when it matters.** A worker that cannot proceed stops and asks. You answer from the
  tray, and the work continues with your answer.
- **Shows you everything in one place.** A tray on every page lists what is running, what is
  waiting, and what needs you. Status updates summarize a project's progress.
- **Plans with you.** A planning conversation per project drafts tickets and work streams for
  you to review before anything reaches GitHub.
- **Picks up what your monitors find.** A label rule starts a workflow on any issue that carries
  its label, so an issue filed by a nightly job or an alert is investigated without you
  attaching anything. See [Monitoring](#monitoring).
- **Runs your own commands as steps.** A workflow can run a command you set in settings, show you
  what it printed, and wait for your approval before the next one. See [Commands](#commands).

## Safe by default

Nothing leaves your machine until you allow it. Reviews are dry runs, tickets stay local, and
publishing, merging, closing issues, commenting on issues, labelling issues, and posting status updates each have their own switch, all off. Workers
cannot push or call GitHub themselves. While merging is off, nothing is merged; once it is on, a
pull request merges as soon as its checks pass. No built-in workflow asks you before merging: Full
Pipeline asks you to approve the plan, and Triage stops for your decision before any change.

## Requirements

- Go 1.25 or newer
- Docker
- `gh`, signed in with the `repo`, `read:org`, and `project` scopes
- `claude`, signed in
- Node and npm, to build the web application

## Use it

```bash
cp .env.example .env   # then set DAFTPUNK_MCP_API_KEY
scripts/web.sh         # build the web application
scripts/dev.sh         # start the server
```

Open `http://localhost:8090`.

1. **Follow a project.** On the settings page, choose the GitHub Projects to follow. Their issues
   appear as tickets.
2. **Turn on dispatch** for a project when you want workers to start on its tickets.
3. **Attach a workflow** to a ticket and start it. Approve the steps that ask for approval. For
   issues a monitoring job files, a label rule can do this for you; see [Monitoring](#monitoring).
4. **Answer questions.** When a worker asks something, answer it in the tray or on the ticket page.
5. **Turn on publishing and merging** in settings once you trust the loop. Until then nothing is
   pushed or merged.

To review a pull request without posting anything:

```bash
curl -X POST localhost:8090/api/v1/reviews \
  -H 'Content-Type: application/json' \
  -d '{"links":["https://github.com/OWNER/REPO/pull/NUMBER"]}'
```

Then open the review in the web application to read the findings and the recommended verdict.

Every setting and its default is listed in `config/env.schema`. Run `scripts/with-env.sh --print`
to see the values in effect, with secrets masked.

## Monitoring

A monitoring job, such as a nightly test run or an alert, can hand its findings to daftpunk by
filing a labelled GitHub issue. A **label rule** on a followed project then attaches a workflow to
the issue and starts it, with no step from you.

### Set it up

1. **Choose a label,** for example `monitor`, and create it in the repository the job files issues
   in.
2. **Have the job add the label** when it files an issue. Two things matter here:
   - **Put the evidence in the issue body.** A worker cannot open links, CI runs, logs, or
     artifacts: it has no GitHub access and no web tools. It sees only the issue and the
     repository. Include what failed and why, the commit that failed, and the last commit that
     passed. Keep raw logs and anything with secrets or customer data out.
   - **Label only issues the job opened itself.** If it reuses an open issue by title, also match
     the author (for GitHub Actions, `author:app/github-actions`), or anyone could open an issue
     with that title and have its text handed to a worker.
3. **Get the issue onto the followed project.** daftpunk only sees issues on projects it follows.
   In the project on GitHub, open **Workflows**, then **Auto-add to project**, and set the filter
   to `is:issue label:monitor` for the repository. A workflow's own `GITHUB_TOKEN` cannot add
   issues to an organization project, so the project adds them itself.
4. **Add the rule in daftpunk.** On the settings page, find the project's card and, under
   **Label rules**, enter the label, choose a workflow, click **Add rule**, then **Save rules**.
   Turn on the project's dispatch if it is off.

**Triage** suits most monitors: a worker investigates and then waits for you to decide what
happens next. Choose **Implement** only for findings that always need a code change, and
remember that it has no approval step of its own.

### What a rule does

On every dispatcher pass, a rule attaches its workflow to an issue and starts it when all of
these hold:

- the project is followed and not closed, its dispatch is on, and dispatch is not paused;
- the issue is open, not archived, and still on the project;
- its Status is a to-do or backlog option, or empty. An issue someone moved to "In progress" is
  left alone;
- it has never had a workflow. A finished or cancelled run is yours to repeat, and attaching a
  workflow yourself takes the ticket away from the rule.

Labels match without regard to case, and when an issue carries several rules' labels, the first
rule in the list wins. A ticket that waits on an open issue it depends on stays attached and starts
on a later pass once that issue closes.

Anyone who can add labels in the repository can start a worker this way. The safeguards above
still apply: workers cannot push, publishing and merging have their own switches, and the
dispatch concurrency limits how many run at once.

### Run issues one at a time

Some workflows must not overlap, for example two that write to the same database. Give each of
them the same `queue` name (set it when you create or change a workflow; built-in workflows are
copied first):

```bash
curl -X PATCH localhost:8090/api/v1/workflows/WORKFLOW_ID -H 'Content-Type: application/json' -d '{"queue": "database"}'
```

Tickets whose workflows name the same queue run one at a time within a project, across workflows.
Names match without regard to case. The highest priority goes first, then the lowest issue
number, and the others stay attached and start by themselves
when their turn comes. A ticket holds its queue from its start
until it is closed, including while it waits for an approval or an answer, and after a failure.
If daftpunk is to close its issue on GitHub, the queue frees only once GitHub has closed it.
An archived ticket, or one removed from the project, holds nothing. Starting one by hand while the
queue is held is refused, and the message names the ticket that holds it. A workflow with no
`queue` is not affected.

While a command or worker runs, daftpunk renews its lease on the ticket in Redis. If the lease is gone,
because the computer slept or Redis restarted, daftpunk takes it back and the run goes on. The run is
stopped only if another attempt holds the lease, or Redis does not answer for a whole `leaseSeconds`.

Closing a ticket, in daftpunk or by closing its issue on GitHub, stops what is running for it: the
command or worker and every process it started. The ticket keeps its lease, and its queue, until
that process has ended, so reopening it and starting again never runs beside the old one. For a
command, the ticket's history records that it was stopped, how long it ran and the end of its
output. The command may have written something before it stopped; daftpunk does not undo that. A
command that finished at the same moment is recorded with its real result.

### Follow what it did

- A ticket's page shows its full history. A rule's attach is recorded as the dispatcher's, with
  the label that matched.
- The **Status updates** page totals a project's worker runs and their cost for the period, and
  `GET /api/v1/runs` lists each run with its cost.
- The dispatch line on the settings page counts the tickets label rules started on the last pass.

## Commands

Some work is not a code change: a report, an export, an import that needs your approval first. A
workflow phase of type `action` with the action `run_command` runs one command you set in settings.

The workflow only **names** the command. What runs is in your settings, so neither an issue nor a
worker can change it:

```bash
curl -X PATCH localhost:8090/api/v1/settings -H 'Content-Type: application/json' -d '{
  "dispatch": {"commands": {"weekly-report": {
    "repo": "OWNER/REPO", "dir": "/absolute/path/to/your/checkout",
    "command": ["node", "scripts/report.ts"], "minutes": 10}}}}'

curl -X POST localhost:8090/api/v1/workflows -H 'Content-Type: application/json' -d '{
  "name": "Weekly report", "phases": [
    {"key": "report", "name": "Report", "type": "action", "action": "run_command", "command": "weekly-report"},
    {"key": "decide", "name": "Decide", "type": "gate", "conditions": [{"type": "human_approval", "prompt": "Read the report."}]}]}'
```

- A command that applies an approved result may refuse because the data changed after the approval.
  Give its phase `"onFailure": {"jumpTo": "dry-run", "maxIterations": 3, "exitCodes": [75]}`: when the
  command exits with 75, the workflow goes back to `dry-run`, and every approval gate in between asks
  again. An earlier approval never applies to the new attempt. The ticket page and the approval say why,
  for example "Import exited with code 75, so Dry run ran again". Any other exit code, a timeout, a lost
  lease and a server stop wait for you, because a command that writes may have changed something.
  Only jumps count toward `maxIterations`; after that many, the phase waits for you. Without
  `exitCodes`, `onFailure` jumps for any failure, as before. `exitCodes` is for `run_command` phases
  only, and each code is 1 to 255.
- It runs only for tickets of the repository in `repo`, on projects with dispatch on.
- It runs in `dir`, your own checkout, not in the ticket's worktree. A worker's changes to a script
  in the worktree therefore never decide what runs. `DAFTPUNK_WORKTREE` holds the worktree's path and
  `DAFTPUNK_TICKET` the issue, so the command can hand files to a worker and take files back.
- It gets the server's environment without daftpunk's own settings. Keep a secret in a file that the
  command reads, not in the command line.
- The end of what it printed is kept with the ticket, shown on its page, and given to later workers.
  **Do not print secrets.**
- A command runs once by default. If it fails, or the server stops while it runs, the phase fails
  and waits for you, because the command may have written something. Two optional settings change
  that for a command that only reads:
  - `safeToRepeat` (default `false`): you state that running it twice does no harm. Then it runs
    again after a server stop, a lost lease, or one of the `retryExitCodes`.
  - `retryExitCodes`: exit codes that mean "try again later", for example `[75]`. Allowed only
    with `safeToRepeat`; settings that set them without it are refused when saved.

  It runs at most 3 times in all, waiting 1 minute and then 5. A timeout and any other exit code
  still wait for you. Each retry is recorded on the ticket and takes no worker while it waits; the
  wait survives a restart, and closing the ticket cancels it. Only when it gives up does daftpunk
  comment on the issue (if issue comments are on). The setting lives with the command, so neither
  an issue nor a worker can change it.
- A `run_command` phase may name exit codes that mean "done, and nothing needs a decision":
  `"skipTo": {"exitCodes": [10], "phase": "finish"}`. On one of those codes the phase succeeds and
  the workflow goes on at `phase`, a later phase of the same workflow. The phases in between, such
  as an approval gate, are recorded as **skipped** (not approved), with the command and exit code,
  in the history and on the ticket's page. Exit 0 and every other code behave as before, and a
  jump back to the gate asks for approval again. Only a `run_command` phase can skip, because its
  command is in your settings, not in the worktree. A merge, or a gate on GitHub checks, can never
  be skipped. A workflow is refused when saved if `phase` is not later, a code is outside 1 to 255,
  or a code is also in `onFailure.exitCodes` or the command's `retryExitCodes`.
- With **Close issues when a workflow finishes** on (settings page, off by default), a workflow that
  finishes without a pull request gets a comment on its issue with what its last command printed, and
  the issue is closed. In a public repository, anyone can read that comment. A workflow that writes
  code, fails, or waits for you leaves its issue open, and so does one that finished before you turned
  the switch on.
- With **Comment on issues** on (settings page, off by default), daftpunk adds a comment to a
  ticket's issue when its workflow starts, when a step waits for your approval, when a worker asks a
  question, and when a step fails and waits for you. Earlier comments are not edited, and nothing is
  posted for steps that pass, automatic retries, or events from before you turned the switch on.
  Set **Mention** to your GitHub login and the three comments that need you start with it.
  - Failure comments name the step, the command, and the kind of failure, never its output. The
    full error stays on the ticket page.
  - Questions and approval prompts are posted only when the repository is private. In a public
    repository, or when that cannot be confirmed, the comment only says that one is waiting.
  - Replies on GitHub are not read: act in daftpunk.
  - Comments come from your own GitHub account, so GitHub may not notify you, even when you are
    mentioned, unless **Your own updates** is on in your GitHub notification settings.
  - Comments are posted only while daftpunk is running. A stopped daftpunk posts nothing.
- With **Label issues with their step** on (settings page, off by default), an issue with a workflow
  carries exactly one label that shows where it is: `daftpunk:waiting` (waiting for a dependency, a
  queue or a free worker), `daftpunk:running`, `daftpunk:needs-approval`, `daftpunk:question`, or
  `daftpunk:failed`. The label is removed when the workflow finishes or is cancelled, and a missing
  label is created in the repository the first time. Labels are fixed text, other labels are never
  changed, and a label rule cannot use a `daftpunk:` label.
  - Labels are set only while daftpunk is running. While it is stopped they stop changing, so an issue
    can show a step that has since ended; the next pass after it starts corrects them.
- It runs once. If it fails, runs out of time, or the server stops, the phase fails and waits for
  you, because the command may have written something.

A worker runs as your user and has a shell, so it could read or change files in `dir` if something
it read talked it into that. Do not treat `dir` as protected from workers.

## Develop

```bash
scripts/test.sh   # build everything and run every test against throwaway services
```

Tests never touch your real data or GitHub and use no Claude Code tokens. `api/openapi.yaml` is
the REST contract, and `docs/design-rules.md` holds the rules to follow when extending the system.
