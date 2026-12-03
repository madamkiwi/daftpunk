# daftpunk

A local control plane for one operator's agentic software delivery. It runs on your own machine,
between GitHub (through the `gh` command-line tool) and Claude Code (`claude`). It dispatches
Claude Code to work on tickets, reviews pull requests, and stops to ask you whenever a decision
needs a human.

## Status

Stages 1 to 4 of 9 are built:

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
   - A failed attempt is retried after 30 seconds, 2 minutes, and 10 minutes. A post whose
     outcome is unknown is never repeated; the review is marked as needing your attention.

Before building a later stage, read its section in `docs/design-rules.md`.

Reviews are queued by hand for now. Picking up review requests automatically, and the session
collector (stage 5), come next.

## Requirements

- Go 1.25 or newer
- Docker, which runs Postgres and Redis
- `gh`, signed in with the `repo`, `read:org`, and `project` scopes. Older releases such as 2.16
  work. Repositories are cloned over HTTPS using `gh`'s own sign-in, so no SSH key is needed.
- `claude`, signed in

## Run it

```bash
cp .env.example .env   # then set DAFTPUNK_MCP_API_KEY
scripts/dev.sh
```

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
| `scripts/` | The configuration loader, the development runner, and the test runner. |
| `testdata/fakebin/` | Fake `claude`, `gh`, and `git` programs used by the tests. |
