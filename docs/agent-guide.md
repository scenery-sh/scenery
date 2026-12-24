# Scenery Agent Guide

Concise reference for AI coding agents working on Scenery applications.
Retrieve this guide offline in any app workspace with `scenery help --agent`.

## 1. Agent Workflow (Static First, Live When Running)

Do **not** read generated `scenerycontract/` directories or grep blindly for callers.
Ask Scenery for structured JSON context first:

### Static inspection (works offline, no running host required)

```sh
# Inspect a module, service, operation, record/enum/union, event, route, or file[:line]
scenery context --for <module|service|operation|type|event|route|file[:line]> -o json

# Validate .scn contracts and native handlers (returns file:line, signature, contract_types, used_by)
scenery check -o json

# Regenerate stale Go contracts / TypeScript clients and verify in one pass
scenery check --fix -o json

# Inspect exact resource schemas and command grammar
scenery schema <kind> -o json
scenery help <command> -o json
```

What `scenery context --for ... -o json` gives you in one call:
- **Exact handler `file:line` + target `signature`** and resolved **`contract_types`** (input fields and outcome variant constructors for Go, Rust, TS/JS, and Python).
- **Effective operation view (`effective`)** after applying `service.http_defaults`, `http_gateway` limits/timeouts/`base_path`, `operation.http` shorthands, `auto_bind`, inline records, `problems`, implicit direct executions, and `subscription`/`schedule` triggers.
- **Blast radius (`used_by`)** across sibling `.scn` modules (`service.client`, `subscription`, `schedule`, `invalidates`/`updates`, `authorization.check`, `mcp_server`, `assistant`, type refs), `typescript_client` targets, and authored frontend `.ts`/`.tsx`/`.js`/`.jsx` files with exact `file:line`.

### Check and recover

Plain `scenery check` reports stale managed files. Use `scenery check --fix` to
refresh them and see any remaining errors in one command. Outside CI, explicitly
setting `SCENERY_EXECUTION_PURPOSE=development` opts plain checks into the same
refresh behavior. Use `scenery check --check` for a read-only gate, including
in CI. A cache hit still verifies selected inputs. Unrelated build output can
change without invalidating the result.

Preview `scenery validate changed --base main --dry-run -o json` before
running it without `--dry-run`. Explicit profiles, manual checks and justified
exemptions take precedence. For uncovered files Scenery can select a Go
package or a locked Cargo package. A workspace manifest or lock change
selects the whole Cargo workspace. Default-feature Cargo tests only verify
Rust sources reported as compiler inputs. For other features, targets,
shaders or build scripts, add the appropriate commands to a profile in
`.scenery.json`. Use `selection.suggested_profiles` for names and literal
path patterns. Suggestions never run or mark a path as checked.

Run `scenery telemetry report --since 96h -o json` and inspect `cli.checks`.
It includes cache misses by reason, phase timings, compilations, refreshed
files and Go analysis counts. Where a previous Go verification is available,
module counts compare current Scenery module contract digests with that
baseline. New modules count as changed. Removed modules and app-level
resources are outside the current set. Older records lack phase detail.

Time to green includes editing time from the first failed check to the end of
the next successful check for the same app ID. Worktrees of that app can
overlap. Usage errors are excluded and unresolved episodes are counted
separately. The p95 requires at least 20 recoveries. Set `SCENERY_CALLER=agent`
when the invoking tool is unknown. The telemetry field `purpose_source` distinguishes
explicit purposes from verification inferred in CI.

### Preview a contract change

Run `scenery change --against main -o json` with a Git ref or a local baseline
directory. Inspect the affected operations, Go handlers, frontend call sites,
generated clients, planned actions and refusals. A completed preview exits 0
even when the change is incompatible. The `rolling_upgrade` result is advisory.
Use `scenery verify --against main` to enforce compatibility.

To opt a JSON response into automatic migration, give it a filename ending in
`.scenery-fixture.json` and identify its binding and response explicitly.

```json
{
  "scenery_fixture": {"binding": "items/binding/get_item_http", "response": "ok"},
  "body": {"id": "42", "label": "Answer"}
}
```

With a change from string to int32, `scenery change --against main --fix`
regenerates managed files and changes only `"id": "42"` to `"id": 42` in
this fixture. The command supports canonical decimal strings in range for
int32 or uint32, including optional fields and nested records in JSON result
bodies. The field must resolve to the same record and wire name in both
revisions. Scenery validates the full rewritten body against the current
response schema, including constraints such as minimum and maximum. Migrate
other type changes, lists and unions manually.

A refusal blocks all planned writes and exits 3 in fix mode. Check for an
unknown binding, malformed header, duplicate key, missing required field,
ambiguous value such as `"042"`, symlink or file larger than 8 MiB.
Regeneration and fixture migration have separate write transactions. If a
concurrent edit stops the second one, the first may already have completed.
On a conflict, Scenery rolls back the fixtures it wrote, leaving subsequent
edits and deletions intact. Review the reported action statuses and any
concurrent edits before retrying.

### Live dev runtime (when `scenery up` is running)

Check `scenery ps -o json`:
- If `dev_mcp_url` is present, prefer the live `scenery-dev` MCP server tools:
  `scenery_graph`, `scenery_db_schema`, `scenery_call`, `scenery_replay`, `scenery_trace`, `scenery_status`.
- Or use the equivalent JSON CLI commands:

```sh
scenery call <target> -o json
scenery durable run <target> -o json
scenery db query --service <module> '<sql>' -o json
scenery replay <report-token> --emit-test -o json
scenery test --changed -o json
scenery add module <name> --runtime go|rust|ts|js|python -o json
```

Start a new application with `scenery new <name> [--runtime go|rust|ts|js|python] [--frontend vite] [--db] [--auth] -o json`: it writes a concise app (`app.scn`, a `hello` starter module with `GET /api/hello/ping`, a starter test, optional `provider.postgres` data source with pinned `app.lock.scn`, standard session auth, and a Vite frontend using `typescript_client`), generates contracts, and compiles it offline. Follow its `next` steps (`scenery check` validates native implementations).

Deploy with `scenery build --oci <image>` and derive manifests for that image from the compiled graph (no Docker needed): `scenery build --compose|--k8s [--image <ref>] [--replicas <n>] [--split-roles] [--namespace <name>] -o json` writes `dist/deploy/<format>` with a `config.snapshot.json` whose secrets are `{"$env": "NAME"}` references, plus PostgreSQL, storage and probe wiring the graph needs.

## 2. Concise `.scn` Conventions

### Always explicit (fail-closed)
- `http_gateway.exposure` (`"internet"`, `"private_network"`, `"application"`, `"local"`).
- `service.runtime` (`"go"`, `"rust"`, `"ts"`, `"js"`, `"python"`).
- `export "<name>" { value = ... }` to expose a module's public operations, bindings, events, or types.
- `input` / `var` for deployment-phase configuration (`phase = "deployment"`), capability `requires`, and external/registry packages.
- **Persisted identities:** `durable.external_name` (and `execution.external_name`) and database `storage_name` stay explicit so renaming operations/modules never silently alters persisted job or database identities.
- `auto_bind = true` (opt-in on `service.http_defaults` or `http`).

### Automatically inferred or synthesized (omit unless overriding)
- **Built-in providers:** referencing `provider.postgres`, `provider.storage`, or `provider.durable` synthesizes `app/provider/<name>` automatically. Run `scenery provider lock -o json` to pin `app.lock.scn`.
- **Workspaces, toolchains, and targets:**
  - Go: inferred from `go.mod` (`toolchain` line or exact `go X.Y.Z`; non-exact `go X.Y` fails closed with `SCN6132`).
  - Rust (`1.99.1`), JS/TS Bun (`1.3.14`), and Python (`3.14.6`): workspaces, toolchains, and `development`/`artifact` targets synthesize automatically when services use those runtimes.
- **Managed generated roots:** `<module>/scenerycontract`, `internal/scenerygen` (when Go is used), and source-materialized `typescript_client.output_root` (`materialization != "cache"`) are managed automatically without a `workspace` block.
- **Gateway and TypeScript client defaults:**
  - `http_gateway` defaults `base_path = "/"`, `cors = std.cors.none`, `trusted_proxies = std.trusted_proxies.none`, `forwarded = std.forwarded_headers.reject`.
  - `typescript_client` defaults `module = "esm"`, `runtime = "fetch"`, and `gateways` when the app declares exactly one `http_gateway`.
- **Module contract coordinates, constructors, and handlers:**
  - Local modules infer `go_contract.import_path` (`<go_module>/<dir>`), `rust_contract.crate` (from `<module>/Cargo.toml`), `js_contract.entry` (`service.ts`/`service.js`), and `python_contract.entry` (`service.py`).
  - Omitted `service.implementation` defaults constructor to `NewService` (Go), `newService` (TS/JS), or `new_service` (Rust/Python).
  - Omitted `operation.handler` defaults method to `PascalCase` (Go), `camelCase` (TS/JS), or `lower_snake_case` (Rust/Python).
- **Direct root and sibling module references:**
  - Local modules reference root resources directly (`http_gateway.public_api`, `data_source.main`, `authentication.session`) and sibling module exports directly (`module.<sibling>.<export>`).
  - External/locked packages cannot reference ambient root resources, root types, or sibling modules; they must declare explicit `input` blocks.
- **Operation & event shorthands:**
  - Single-service `operation.service` default, `service.http_defaults`, inline `operation.http`, inline `input {}` / `result` / `error` fields, `problems = ["not_found", ...]`, and default HTTP `200`/`204`/`problem_json` responses.
  - Inline `event.payload { field ... }` (expands to `<event>_payload` record) and `idempotency_key = payload.<field>` (or `[payload.a, payload.b]`; also supported on `operation` with `input.<field>`).
  - `operation.internal = true` expands to a canonical internal `binding` (`<op>_internal`, `protocol = "internal"`, `principal = "inherit"`); still requires explicit `export` to expose across modules.
  - `operation.durable { external_name = "..." ... }` expands to a canonical durable `execution` (auto-selects sole `execution_engine`, defaults `revision = 1`, `timeout`/`lease`/`attempts`/`retry`/`retention`, and `deduplication` for keyed idempotency; `external_name` is always required).
  - `operation.on = <event>` (or `on { event = ..., name = ... }`) expands to a canonical `subscription` and inherits the event's payload as `operation.input` when omitted; `operation.every = "<duration>"` (or `schedule { every = "...", name = "...", overlap = "..." }`) expands to a canonical `schedule` (defaulting `input = std.type.unit` when omitted).

## 3. Minimal Example

```hcl
# app.scn
application "shop" {}

http_gateway "public_api" {
  exposure = "internet"
}

data_source "main" {
  provider = provider.postgres
}

module "pricing" { source = "./pricing" }
module "orders"  { source = "./orders" }

typescript_client "public_api" {
  package     = "@example/shop-client"
  output_root = "web/generated"
}
```

```hcl
# orders/package.scn
package "orders" {}

service "orders" {
  runtime = "go"
  dependency "database" { instance = data_source.main }
  client "pricing"      { binding = module.pricing.quote_internal }

  http_defaults {
    gateway        = http_gateway.public_api
    authentication = std.authentication.none
    authorization  = std.authorization.public
    pipeline       = std.pipeline.empty
    auto_bind      = true
  }
}

operation "create_order" {
  problems = ["not_found"]

  input {
    field "sku" { type = string }
  }

  result "ok" {
    field "id" { type = string }
  }

  http {
    method = "POST"
    path   = "/orders"
  }
}

export "create_order" { value = operation.create_order }
```

## 4. Pointing App Repos at This Guide

Add one line to an application repository's `AGENTS.md`:

```md
Before editing `.scn` files or worker handlers, run `scenery help --agent` and use `scenery context --for <target> -o json` / `scenery check -o json`.
```
