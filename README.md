<p align="center">
  <img src="docs/assets/readme/hero.svg" alt="Scenery. Polyglot application microkernel, toolchain, and agent harness." width="100%">
</p>

<p align="center">
  <a href="#architecture"><b>Architecture</b></a>
  &nbsp;·&nbsp;
  <a href="#how-it-works"><b>How it works</b></a>
  &nbsp;·&nbsp;
  <a href="#what-you-get"><b>What you get</b></a>
  &nbsp;·&nbsp;
  <a href="#deploy"><b>Deploy</b></a>
  &nbsp;·&nbsp;
  <a href="#built-for-ai-agents"><b>AI agents</b></a>
  &nbsp;·&nbsp;
  <a href="#built-for-software-factories"><b>Software factories</b></a>
</p>

<p align="center">
  <img alt="Runtimes: Go · Rust · TS/JS · Python" src="https://img.shields.io/badge/runtimes-Go_%C2%B7_Rust_%C2%B7_TS%2FJS_%C2%B7_Python-00ADD8?style=flat-square">
  <a href="LICENSE"><img alt="License: Apache 2.0" src="https://img.shields.io/badge/license-Apache_2.0-8B5CF6?style=flat-square"></a>
  <img alt="Kernel: Rust scenery-kernel" src="https://img.shields.io/badge/kernel-Rust_scenery--kernel-F97316?style=flat-square">
  <img alt="Used in production" src="https://img.shields.io/badge/used_in-production-22C55E?style=flat-square">
  <img alt="Status: active development" src="https://img.shields.io/badge/status-active_development-F59E0B?style=flat-square">
</p>

**Scenery is a polyglot application microkernel, toolchain, and agent harness.**
Describe *what your app is* (APIs, durable jobs, domain events, data, auth,
schedules) in small `.scn` files and write *what it does* in **Go, Rust,
TypeScript/JavaScript, or Python**. One Rust application host (`scenery-kernel`)
owns public ingress, auth, policy, durable execution, events, storage, and
telemetry, while your services run underneath as long-lived, contract-attested
native workers.

## Architecture

Scenery is **not** a VM hypervisor and **not** a cold-start FaaS/Lambda
runtime. It is an **application host** with a strict capability boundary:

```text
                       .scn + .scenery.json
                                │
                                ▼
       ┌────────────────────────────────────────────────────────┐
       │           scenery-kernel (Rust application host)       │
       │  • Same-origin ingress: /api/* → services, / → Vite    │
       │  • Contract codecs, validation, SSE, OpenAPI 3.1.1     │
       │  • Auth, sessions, OIDC, secrets, policy evaluation    │
       │  • Durable jobs, schedules, transactional event bus    │
       │  • Storage (local / S3), OTLP telemetry, MCP           │
       └──────┬─────────────┬─────────────┬─────────────┬───────┘
              │  Worker ABI v1 (HTTP/2 over private Unix sockets)
      ┌───────▼──┐   ┌──────▼───┐   ┌─────▼────┐   ┌────▼─────┐
      │    Go    │   │   Rust   │   │ TS / JS  │   │  Python  │
      │  worker  │   │  worker  │   │  (Bun)   │   │   (uv)   │
      └───────┬──┘   └──────────┘   └─────┬────┘   └────┬─────┘
              └────────────────────┬──────┴─────────────┘
                           native PostgreSQL
```

- **Capability boundary, not a VM sandbox** — `scenery-kernel` keeps
  `Authorization`, `Cookie`, secrets, and policy enforcement at the host
  boundary. Workers authenticate over private Unix domain sockets with
  per-instance bearer tokens and opaque `X-Worker-Scope` headers; they cannot
  forge principals, tenants, or generations and reach other services, storage,
  events, and OAuth tokens only through scoped `/host/v1/*` capabilities
  (`internal/workerabi`, `sdk/rust/scenery-wire`).
- **Long-lived native workers, not cold-start functions** — Each service runs
  as a warm OS process—Go, JS/TS, and Python workers open native PostgreSQL
  pools (`pgx`, etc.; Rust SQL supply is planned)—supports
  binary streaming and typed SSE (`stream_out`), and hot-swaps independently
  with graceful drain when code changes.
- **Same topology in dev and production** — Local `scenery up` and production
  `scenery build` / `--oci` bundles run the same manifest-driven
  `scenery-kernel` + worker topology (with Vite HMR proxied in dev and static
  frontend assets served directly by `scenery-kernel` in production).

## How it works

<p align="center">
  <img src="docs/assets/readme/how-it-works.svg" alt="Declare .scn files, implement typed workers, run scenery up." width="100%">
</p>

**1. Declare what exists** in `package.scn` (one canonical graph for every language;
see [`examples/shortlink`](examples/shortlink) for a complete Go + Rust + TypeScript + Python + React app):

```hcl
package "pricing" {}

service "pricing" {
  runtime = "rust" # or "go", "ts", "js", "python"

  http_defaults {
    gateway        = http_gateway.public_api
    authentication = std.authentication.none
    authorization  = std.authorization.public
    pipeline       = std.pipeline.empty
    auto_bind      = true
  }
}

operation "quote" {
  input {
    field "amount" { type = string }
  }

  result "ok" {
    field "amount" { type = string }
  }

  http {
    method = "POST"
    path   = "/quote"
  }
}
```

**2. Implement the service** in the language that fits each module against its
generated `scenerycontract` (see [`testdata/apps/polyglot`](testdata/apps/polyglot)
for a full Go + Rust + TypeScript + Python + React app):

```go
// Go worker
func (*Service) Quote(_ context.Context, in contract.QuoteInput) (contract.QuoteOutcome, error) {
	return contract.QuoteOk{Value: contract.QuoteResult{Amount: in.Amount}}, nil
}
```

```rust
// Rust worker
impl PricingService for Service {
    async fn quote(&self, _ctx: sdk::Context, input: QuoteInput) -> sdk::Result<QuoteOutcome> {
        Ok(QuoteOutcome::Ok(QuoteResult { amount: input.amount }))
    }
}
```

Scaffold a new module in any supported runtime with one command:

```sh
scenery add module billing --runtime rust -o json
# --runtime go | rust | ts | js | python
```

**3. Run the whole app** with `scenery up`:

```sh
scenery up
curl --json '{"amount":"42"}' http://localhost:4624/api/quote
```

## What you get

- **Polyglot services in one bundle** — Mix Go, Rust, JS/TS (Bun), and Python
  (`uv` zipapp) services behind one `.scn` contract. Swapping a service's
  runtime preserves its contract revision.
- **Typed HTTP, streaming & OpenAPI 3.1.1** — Declared records, exact wire
  codecs (`bigint`, `decimal`, `optional`/`nullable`), binary streams, typed
  SSE (`stream_out`), neutral end-user HTTP surfaces, and deterministic
  brand-neutral OpenAPI 3.1.1 export.
- **Durable jobs, schedules & domain events** — Transactional PostgreSQL domain
  event bus (`event` / `publisher` / `subscription`) with durable fan-out
  across languages, retries, timeouts, leases, revisioned inputs, and
  idempotency keys.
- **Managed PostgreSQL & S3-compatible storage** — Docker Postgres per
  worktree, checksummed migrations (`scenery db migrate`), PostgreSQL template
  branching for fast isolated tests, snapshots, and tenant-scoped local or
  S3/R2/MinIO/GCS object storage.
- **Built-in auth, connections & MCP** — Sessions, organizations, invites,
  encrypted OAuth2/OIDC user connections, and provider-neutral MCP servers &
  supervised assistants.
- **Same-origin frontends & TypeScript clients** — Vite dev proxy with HMR,
  static production asset serving from `scenery-kernel`, exact TypeScript `fetch`
  clients, and optional React client adapters.
- **First-class telemetry** — Local logs, traces, and metrics queryable as JSON
  via `scenery logs`, `traces`, and `metrics`, plus production OTLP/HTTP export.
- **Per-worker live rebuilds** — Edits rebuild and hot-swap only touched
  workers with generation pinning and graceful drain while unaffected workers
  keep serving.

## One command, the whole app

<p align="center">
  <img src="docs/assets/readme/scenery-up.svg" alt="scenery up supervises scenery-kernel, polyglot workers, Postgres, frontends, and observability." width="100%">
</p>

| Command | Purpose |
|---|---|
| `scenery new <name> [--runtime <go\|rust\|ts\|js\|python>] [--db] [--auth]` | Scaffold a new app with a starter module |
| `scenery up` | Build, start, and watch `scenery-kernel`, workers, Postgres, and frontends |
| `scenery ps` | List running apps and URLs (`--wait -o json` waits for the current source revision) |
| `scenery context --for <target> -o json` | Read static handler `file:line` & signatures, `contract_types`, `effective` operations, and cross-module + frontend `used_by` blast radius |
| `scenery test [<module>...] [--branch-db] [--with-host] -o json` | Refresh contracts and run native module tests (add `--branch-db` or `--with-host` for PostgreSQL template branching) |
| `scenery call <target> -o json` | Invoke the current local runtime and return its result, logs, and spans |
| `scenery replay <token> [--emit-test] -o json` | Deterministically replay an `SCN9xxx` failure report and optionally emit a regression test |
| `scenery db query --service <module> '<sql>' -o json` | Run one parameterized statement in the module's PostgreSQL schema (`--param`, `--limit`, `--timeout`) |
| `scenery durable run <target> -o json` | Run a durable execution or schedule in the dev Host and collect its result, logs, and spans (`--wait=false` for async dispatch) |
| `scenery add module <name> --runtime <go\|rust\|ts\|js\|python> -o json` | Scaffold a module and starter test, generate contracts, and check the app |
| `scenery build [--oci <image> \| --compose \| --k8s]` | Build a self-contained Host bundle, a distroless Linux OCI container image, or Docker Compose / Kubernetes manifests for it |
| `scenery openapi` | Emit a brand-neutral OpenAPI 3.1.1 document for declared HTTP gateways |
| `scenery logs --follow` | Stream application logs |
| `scenery check -o json` | Validate `.scn` declarations and worker contracts across runtimes with `file:line`, expected signatures, and `used_by` blast radius |
| `scenery change --against main -o json` | Preview contract changes and their consumers before migrating test fixtures |
| `scenery telemetry report --since 96h -o json` | Find costly failed commands, recurring runtime issues and check recovery times |
| `scenery generate` | Regenerate worker contracts, TypeScript clients, OpenAPI, and SQLC outputs |
| `scenery down` | Stop the app |
| `scenery doctor` | Verify host and app prerequisites |

Discover exact command grammar with `scenery help <command> -o json`, or print the offline AI-agent guide with `scenery help --agent` ([`docs/agent-guide.md`](docs/agent-guide.md)).

### Find development bottlenecks

Run `scenery telemetry report --since 96h --app <app-id>`. The report lists
the ten most expensive groups of failed command completions by elapsed time
(`cli.failed_commands` in JSON). Overlapping commands can run concurrently.
Startup samples and daemon lifetimes are excluded. The ten most frequent
runtime issues (`cli.runtime_issues`) are ranked separately by occurrence count.

During development the first failure is journaled immediately. Repeats for
the same generation, component, target and error class are summed per UTC
minute. A delta belongs to the window containing its last failure. The first
and last timestamps describe the entire observed episode. Only a successful
operation on that target in the same generation records recovery. An abrupt
exit can lose pending repeats. A shutdown, reload or gap in observations
does not establish recovery. Older individual records contribute one each
and show a range of observations without assuming a continuous outage.

## Deploy

`scenery build` writes a self-contained bundle that runs on any host of the
same platform; `scenery build --oci <image>` builds a distroless Linux image
(`gcr.io/distroless/cc-debian12`) for Docker, Kubernetes, Fly, or a VM
(`--platform linux/amd64|linux/arm64`, or `--oci-context <dir>` to hand the
reproducible Dockerfile context to CI):

```sh
scenery build --oci registry.example.com/shop:1.4.0
docker run -p 4000:4000 \
  -v ./config.json:/etc/shop/config.json:ro -e SCENERY_CONFIG_FILE=/etc/shop/config.json \
  -e STRIPE_KEY -e DATABASE_URL \
  -e OTEL_EXPORTER_OTLP_ENDPOINT=https://otel.example.com \
  -e OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer%20$OTEL_TOKEN" \
  registry.example.com/shop:1.4.0
```

`scenery build --compose` and `scenery build --k8s` derive deployment manifests
from the compiled graph without Docker or toolchains: a `config.snapshot.json`
with `{"$env": ...}` references for every declared secret, PostgreSQL when the
graph needs SQL, hardened distroless-nonroot containers, `/healthz` and
`/readyz` probes, and `--split-roles` ingress/worker workloads
(`--image`, `--replicas`, `--namespace`; output in `dist/deploy/<format>`):

```sh
scenery build --compose --image registry.example.com/shop:1.4.0
scenery build --k8s --image registry.example.com/shop:1.4.0 --split-roles --replicas 3 --namespace prod
```

Configuration snapshots reference injected secrets as `{"$env": "STRIPE_KEY"}`;
object stores support local disks or S3, R2, MinIO, and GCS buckets (SigV4);
and replicas sharing `DATABASE_URL` claim schedule slots in PostgreSQL so each
slot runs once.

## Built for AI agents

Every command supports `-o json` (or `-o jsonl` for streams) with exact schema
revisions, producer identity, and stable `SCNxxxx` diagnostics. Agents can load
the embedded guide (`scenery help --agent`, sourced from
[`docs/agent-guide.md`](docs/agent-guide.md)), inspect exact handler signatures,
resolved `contract_types`, `effective` operations, and cross-module + frontend
`used_by` blast radius statically without reading generated `scenerycontract/`
files, or talk to the live `scenery-dev` MCP server (`dev_mcp_url` in
`scenery ps -o json`) when `scenery up` is running:

```sh
scenery help --agent
scenery context --for <module|service|operation|type|event|route|file[:line]> -o json
scenery inspect routes -o json
scenery check --check -o json
scenery change --against main -o json
scenery call <target> -o json
scenery replay <report-token> --emit-test -o json
scenery durable run <target> -o json
scenery test --changed -o json
scenery traces list --status error -o json
scenery validate changed --base main -o json
scenery harness -o json --write
```

Discover exact command grammar with `scenery help <command> -o json`.

Use `scenery check --fix` to refresh stale generated files and report any
remaining errors. Outside CI, `SCENERY_EXECUTION_PURPOSE=development` enables
this behavior for plain `check`. The `--check` flag always keeps the gate
read-only. See the [agent guide](docs/agent-guide.md#preview-a-contract-change)
for the opt-in fixture format and migration limits.

### Test a generated client offline

The generated `testing.ts` module turns typed outcomes into HTTP responses
using the same field names and codecs as the client. For example, from
[`examples/webhook-inbox/client`](examples/webhook-inbox/client):

```ts
import { createScenarioClient } from "./generated/testing.js";

const scenario = createScenarioClient([
  { method: "status", outcome: {
    kind: "result", name: "missing", value: { eventId: "evt-42" },
  } },
]);
const result = await scenario.client.status({ eventId: "evt-42" });
if (result.name !== "missing") throw new Error("Expected an unknown event");
scenario.assertDone();
```

The client consumes responses in order and fails on unexpected requests.
Pass a raw `response` in place of `outcome` to test malformed payloads,
streams, or custom HTTP metadata. Import the helper directly in tests.

## Built for software factories

<p align="center">
  <img src="docs/assets/readme/worktrees.svg" alt="Isolated Git worktrees running side by side." width="100%">
</p>

Each Git worktree runs a fully isolated copy of the app with its own URL,
PostgreSQL database, object storage, and telemetry — letting multiple agents or
branches run and verify in parallel on one machine:

```sh
scenery worktree create new-checkout
cd ../myapp-new-checkout
scenery up --detach
scenery ps
```

## Quick start

Install the prebuilt `scenery` CLI and `scenery-kernel` for darwin-arm64,
linux-amd64, or linux-arm64; no Go or Rust needed to build Scenery itself:

```sh
curl -fsSL https://raw.githubusercontent.com/scenery-sh/scenery/main/scripts/install.sh | sh
scenery new myapp && cd myapp && go mod tidy && scenery up
```

`scenery new` pins the installed release as `framework_version` in
`.scenery.json`, so the app runs on the prebuilt executable; `go mod tidy`
records the matching `scenery.sh` SDK checksums in `go.sum`.

Pin a release or install directory with
`sh -s -- --version v0.4.0 --dir ~/.local/bin`. Services need their own
runtime (**Go** for the default `--runtime go`, **Bun** for JS/TS, **`uv`** for
Python), and managed PostgreSQL needs **Docker**.

### Building from source

Building Scenery from source requires **Go 1.27+** and **Rust via `rustup`
with toolchain `1.99.1`** (every app builds the `scenery-kernel` host on first
run):

```sh
git clone https://github.com/scenery-sh/scenery.git
cd scenery
go install ./cmd/scenery
scenery doctor
```

Explore [examples/shortlink/README.md](examples/shortlink/README.md),
[examples/webhook-inbox/README.md](examples/webhook-inbox/README.md), and
[testdata/apps/polyglot](testdata/apps/polyglot).

Report vulnerabilities privately via [SECURITY.md](SECURITY.md).
Licensed under [Apache 2.0](LICENSE).

<p align="center">
  <img src="docs/assets/readme/mark.svg" width="40" alt="Scenery logo">
</p>
