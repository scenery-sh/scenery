# scenery Agent Instructions

Use Czech with developers; keep code, comments, tests, docs, and commits in English. Keep solutions simple and task-scoped.

- Continue authorized edits, builds, cached tests, and worktree `scenery up`; ask only for material scope choices. Do not spawn subagents unless explicitly asked.
- Validate with `.scenery/harness/bin/scenery`. Do not run `go install ./cmd/scenery` unless a human explicitly requests it.
- Preserve unrelated dirty work and runtime/data ownership; only humans may modify the top-level roadmap document unless instructed.
- Run `go run ./scripts/verify --summary --write` (or `--quick` for scoped/doc checks) and complete `.scenery/harness/agent-context-summary.json` (`changed_area.recommended_commands`).
- PostgreSQL must be >= 19; run live Postgres tests via `./scripts/test-postgres.sh` (pinned image from `cmd/scenery/dev_services_postgres.go`), never against host `initdb`/`postgres` binaries.
- Ship exact task paths via `./scripts/ship.sh "<msg>" <paths...>` once checks pass unless told not to push.
