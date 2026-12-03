# daftpunk

A local control plane for one operator's agentic software delivery. It runs on your own machine,
between GitHub (through the `gh` command-line tool) and Claude Code (`claude`). It dispatches
Claude Code to work on tickets, reviews pull requests, and stops to ask you whenever a decision
needs a human.

## Status

Stages 1 to 3 of 9 are built:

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

Code review is the next stage (stage 4).

## Requirements

- Go 1.25 or newer
- Docker, which runs Postgres and Redis
- `gh`, signed in with the `repo`, `read:org`, and `project` scopes
- `claude`, signed in

## Run it

```bash
cp .env.example .env   # then set DAFTPUNK_MCP_API_KEY
scripts/dev.sh
```

The server listens on `http://127.0.0.1:8090`. Postgres uses port 5439 and Redis uses 6389. If
something else already uses those ports, set `DAFTPUNK_PG_PORT`, `DAFTPUNK_REDIS_PORT`, and the
two connection URLs in `.env`.

`config/env.schema` lists every setting and its default. To see the values in effect, with
secrets masked, run:

```bash
scripts/with-env.sh --print
```

## Test

```bash
scripts/test.sh
```

This builds everything and runs every test. Tests use throwaway databases on ports 5449 and 6399
and a fake `claude`, so they never touch your real data and use no Claude Code tokens.

## Layout

| Path | Contents |
|---|---|
| `api/openapi.yaml` | The REST contract. The Go handlers are generated from it. |
| `cmd/daftpunk` | The server's entry point. |
| `internal/` | The server's packages: startup, settings, prompts, harness, runs, and so on. |
| `migrations/` | Plain SQL schema files, applied in timestamp order. |
| `scripts/` | The configuration loader, the development runner, and the test runner. |
