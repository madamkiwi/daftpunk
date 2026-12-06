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

## Safe by default

Nothing leaves your machine until you allow it. Reviews are dry runs, tickets stay local, and
publishing, merging, and posting status updates each have their own switch, all off. Workers
cannot push or call GitHub themselves. Every merge waits for your approval.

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
3. **Attach a workflow** to a ticket and start it. Approve the steps that ask for approval. To
   skip this for issues filed by a monitoring job, add a **label rule** to the project, such as
   `daftpunk:implement` starts Implement. An open issue in a to-do Status that carries the label,
   and never had a workflow, is attached and started on its own while the project's dispatch is on.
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

## Develop

```bash
scripts/test.sh   # build everything and run every test against throwaway services
```

Tests never touch your real data or GitHub and use no Claude Code tokens. `api/openapi.yaml` is
the REST contract, and `docs/design-rules.md` holds the rules to follow when extending the system.
