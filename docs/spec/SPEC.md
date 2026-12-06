# Scenery Specification (Compact Reference)

Authoritative machine schemas live in `internal/spec`, `scenery schema <kind> -o json`,
and `docs/schemas/*.schema.json`. This document summarizes the normative `.scn`
language and runtime contract.

## 1. Files & Graph Model

- `.scenery.json`: app root marker and independent runtime configuration (`name`,
  `id`, `envs`, `frontends`, `build`, `watch`, `storage`, `generators`,
  `database`, `validation`, `auth`, `observability`). `framework_version` can
  select an exact prebuilt framework version without a `go.mod`.
- `app.scn`: root application declarations (`workspace`, `application`,
  `go_module`, `go_toolchain`, `go_target`, `rust_workspace`, `rust_toolchain`,
  `rust_target`, `js_workspace`, `js_toolchain`, `js_target`,
  `python_workspace`, `python_toolchain`, `python_target`, `http_gateway`,
  `authentication`, `authorization`, `pipeline`, `provider`, `data_source`,
  `execution_engine`, `secret_store`, `secret`, `module`, `module_defaults`,
  `typescript_client`, `mcp_server`, `assistant`).
- The optional singleton `module_defaults { inputs = { ... } }` supplies
  inputs to every root `module` whose package declares an input of that name.
  Inputs written on the `module` block override it.
- Every local root module (`source = "./..."`) implicitly adds
  `<source>/scenerycontract` to `workspace.managed_generated_roots`. A
  `go_target` with `role = "contract"` that omits `packages` checks the
  `scenerycontract` package of every `go_contract` module its `go_module`
  owns.
- `generators.sqlc`: a sqlc schema path `<dir>/schema.sql` next to a
  `database.migrations` directory `<dir>/<migrations>` is generated from
  those migrations, in order, during `scenery generate sqlc`. This happens
  when the file is missing or was written by an earlier projection. Set
  `project_migration_schemas = true` to also replace an authored file.
- `<module>/package.scn`: package-local declarations (`package`, `input`,
  `export`, nested `module`, `service`, `record`, `enum`, `union`,
  `operation`, `execution`, `binding`, `schedule`, `event`, `subscription`,
  `page`, `renderer`, `react_component`, `status_map`, `form_dialog`,
  `table_page`, `split_page`, `content_page`, `workspace_page`, `detail_page`).
- `app.lock.scn`: locked external provider/module integrity digests.

`.scn` uses a deterministic HCL-like syntax compiled into a typed,
content-revisioned graph (source, effective, and expanded views). Source files
must stay inside the workspace with no symlinks. Go comments and `init()`
register nothing.

Every application runs on the Rust application host (`scenery-kernel`) over
Worker ABI v1, whatever languages its services use. Go, Rust,
JavaScript/TypeScript, and Python services are workers of one host bundle.

## 2. Core Kernel

```text
operation + binding + execution + policy
```

- **operation**: logical capability bound to a `service` (defaulting to the
  module's sole `service` when omitted), with typed `input`, named `result`
  variants (`outcomes`), optional `error` variants (or `problems = [...]`
  shorthand for standard `std.type.problem` errors), optional `idempotency`
  (`mode = "keyed"`, `key = [...]`), `handler { method = ... }`, and an
  optional inline `http { ... }` block that lowers into a canonical HTTP
  `binding` (and direct `execution` when `execution` is omitted).
- **binding**: exposes an operation via `protocol = "http"` (on an
  `http_gateway`, inheriting omitted `gateway`, `authentication`,
  `authorization`, `pipeline`, `exposure`, and `codec_profile` from
  `service.http_defaults`, defaulting `protocol = "http"`, `delivery = "call"`,
  `codec_profile = std.codec.http_json_v1`, implicit direct `execution`,
  standard `problem_json` error responses, and single-result `200`/`204`
  responses), `protocol = "internal"` (`visibility = "application" |
  "package"`), or `protocol = "mcp"` (for `mcp_server` capabilities and
  `assistant` surfaces). Direct execution supports `call`, HTTP `stream`
  (exact-length byte body), and HTTP `stream_out` (typed Server-Sent Events via
  `codec = "sse"` on a single `result.*` response, with pre-stream `error.*`
  and admission/transport failures using standard HTTP codecs). Durable
  execution supports `enqueue` and `wait`. HTTP bindings also accept
  `auto_bind` and `rate_limit` (section 5); `service.http_defaults` can set
  both for its bindings.
- **execution**: `mode = "direct"` (timeout) or `mode = "durable"` (`engine`,
  `external_name`, `revision`, `timeout`, `lease`, `attempts`, `retry` with
  optional `on_timeout` defaulting to `false` so attempt timeouts are terminal
  unless opted in, `retention`, `deduplication`, `concurrency`, and optional
  `on_failure { execution = execution.<name> }` targeting a same-service
  durable execution whose input is a closed record with `job_id: string`,
  `task_name: string`, `attempt: int32`, `reason: string`, `error: string`, and
  `input` matching the failed operation's input wire type). Changing persisted
  input while keeping `external_name` requires bumping `revision`.
- **policy**: explicit `authentication`, `authorization` (rules evaluated by
  `internal/contractpolicy` against snake_case `principal.*`: `uid`, `id`,
  `authenticated`, `tenant_id`, `session_id`, `actor_uid`, `impersonating`,
  `superadmin`, `operator_mode`, `auth_method`, `api_key_id`, `scopes`; built-in `std.authorization.operator` requires
  a live, bearer-authenticated `principal.superadmin && principal.operator_mode`
  session and adds `Cache-Control: no-store`), and `pipeline` middleware
  ordering. Superadmin grants are managed via `scenery auth superadmin`
  (never over HTTP); time-boxed tab-isolated operator sessions
  (`POST /auth/operator/start`, `POST /auth/operator/exchange`,
  `POST /auth/operator/refresh`, `POST /auth/operator/stop`) stay separate from
  the shared `app_refresh` browser cookie and require interactive Google OAuth
  step-up confirmation with per-tab PKCE binding in production
  (`prompt=select_account consent`, freshly issued nonce-bound ID token).
- **standard_auth schemes**: an `authentication` with
  `provider = std.provider.standard_auth` selects `scheme`:
  - `session`: bearer session.
  - `api_key` or `session_or_api_key`: tenant-scoped API keys, enabled by
    `.scenery.json` `auth.api_keys { enabled, key_prefix, allowed_scopes }`.
    `key_prefix` defaults to `ak_`. `allowed_scopes` maps each scope to the
    organization roles (`member`, `owner`) that may grant it. Keys arrive in
    `X-Api-Key` or as a prefixed `Authorization: Bearer|ApiKey` token. The
    Host stores only SHA-256 digests in `scenery.scenery_auth_api_keys`. On
    every request it checks expiry, revocation, the creator's active
    membership, the tenant's status, and that the creator's role still
    allows each scope. An API-key principal carries
    `auth_method = "api_key"`, `api_key_id`, and `scopes`. Members manage
    the active organization's keys through `GET`/`POST /auth/api-keys` and
    `DELETE /auth/api-keys/<id>`. Only the creator or an owner may revoke a
    key.
  - `media_cookie` or `session_or_media_cookie`: for read-only `GET` and
    `HEAD` bindings. These serve browser `<img>`, model, and download
    requests that cannot send a bearer token. `POST /auth/media-access`
    issues a 1-hour HttpOnly `app_media_access` cookie signed with
    domain-separated HMAC-SHA256. Only a standard root session that is not
    in operator mode or impersonation receives it. Each request rechecks
    that session and its membership.

### Domain events

- `event "<name>"` declares a required `payload` wire type. Its
  `external_name` is the durable identity and defaults to the event's
  canonical address. Event identities are unique across the application.
  The optional `idempotency` block uses `mode = "none"` or `mode = "keyed"`.
  Keyed events require an ordered `key` list of direct record fields such as
  `[payload.order_id]`.
- `service` declares each local `publisher "<name>" { event = event.<name> }`.
  Workers emit through typed publisher handles in their generated constructor
  input during an active invocation. Events can cross modules through
  `export` and `input { type = resource_ref("event") }`.
- `subscription "<name>"` references an `event` and declares one `invoke`
  block with `operation`, `execution`, `authorization` and `pipeline`.
  The operation belongs to the subscription's module. Its input must have
  the same wire shape as the event payload, including nested types and
  presence. The execution must be durable and target that operation. An
  event can target each operation once.
- The Host evaluates every subscription's authorization against the
  normalized payload and the emitter's invocation identity. It stores the
  event and queues all admitted deliveries in one PostgreSQL transaction.
  The selected execution supplies its existing deduplication and execution
  policy. Consumers process jobs and retry according to that policy.
  See [Worker ABI v1](WORKER-ABI.md) for receipts and cascade limits.

## 3. Types & Canonical Wire Format

Scalar types: `string`, `bool`, `int` / `int32` / `int64`, `uint32` / `uint64`,
`float32` / `float64`, `decimal`, `bytes`, `uuid`, `date`, `datetime`,
`duration`, `size`, `url`, `relative_path`, `json`, `exact_json`. Deployment-phase package
inputs may also declare `host_path`.
Composites: `list(T)`, `set(T)`, `map(T)` (string keys), `tuple(T1, T2, ...)`,
`optional(T)`, `nullable(T)`, `record`, `enum`, `union`.

- `optional(nullable(T))` preserves the distinction between absent fields and
  explicit `null`.
- Unknown fields are rejected by default (`unknown_fields = "reject"`).
- `int32` and `uint32` encode as JSON numbers (`number` in TypeScript, `int32`/
  `uint32` in Go) and are preferred for bounded counts, pagination, versions,
  and dimensions that fit in 32 bits. Integers wider than 32 bits (`int`,
  `int64`, `uint64`) and `decimal` preserve exact precision on the JSON wire
  and in TypeScript (`bigint` / exact string representations).
- `json` carries arbitrary canonical JSON with empty arrays (`[]`) preserved
  and decodes numbers as plain JavaScript `number` (`JsonValue`) in TypeScript;
  opt into `exact_json` (`ExactJsonValue` / `JsonNumber`) when arbitrary
  decimal precision is required in JavaScript.
- Floats use the shortest text that reads back as the same `float32` or
  `float64`, in Go `strconv.FormatFloat(v, 'g', -1, bits)` form (`1`, `0.1`,
  `1e+06`, `1.5e-07`). NaN, infinities and negative zero are invalid.
- Canonical JSON serialization determines contract revisions and idempotency
  key hashes deterministically across runtimes.

## 4. Implementation ABI

- Generated package `<module>/scenerycontract` exports typed input structs,
  sealed outcome interfaces/structs, constructor input (dependencies, declared
  `service.client` and `service.publisher` handles, config), and internal client
  wrappers.
- Service constructor (named by `service.implementation.constructor`, e.g.
  `NewService`): `func <Constructor>(context.Context, contract.<Service>ConstructorInput) (*Service, error)`.
- Operation handler: `func (*Service) <Method>(context.Context, contract.<Op>Input) (contract.<Op>Outcome, error)`.
  Handlers may also return a `*scenery.ProblemError` (e.g. `scenery.NotFound(...)`,
  `scenery.InvalidInput(...)`, `scenery.Conflict(...)`) via `error`; the
  generated worker adapter dispatches matching declared `std.type.problem`
  error variants onto their typed wire outcome while undeclared variants remain
  internal failures. A `*errs.Error` with a client-facing code maps the same
  way:
  - `InvalidArgument`/`OutOfRange` → `invalid_input`
  - `Unauthenticated` → `unauthorized`
  - `PermissionDenied` → `forbidden`
  - `NotFound` → `not_found`
  - `AlreadyExists`/`Conflict`/`Aborted` → `conflict`
  - `FailedPrecondition` → `failed_precondition`
  - `ResourceExhausted` → `rate_limited`
  - `Unavailable` → `unavailable`
  - `DeadlineExceeded` → `timeout`

  Only an explicitly set message reaches the client; wrapped causes never do.
- `scenery.Optional[T]` and `scenery.Nullable[T]` provide `Or(fallback)`,
  `ValueOrZero()`, and `Ptr()`. `scenery.EncodeJSON` and the generic
  `scenery.DecodeJSON[T]` convert values to and from `scenery.JSON`.
- `internal/parse` verifies constructor and handler signatures against the
  compiled graph. Operation-to-operation calls across services go through
  generated `service.client` bindings so auth, policy, tracing, and generation
  pinning are preserved.
- A Rust module declares `rust_contract { crate = "..." }` and services with
  `runtime = "rust"`. The generated contract crate exports service traits,
  typed outcomes, and clients derived from the caller's declarations, mapping
  `service.implementation.constructor` to a snake_case constructor function
  (for example `NewService` → `new_service`). The selected Cargo target checks
  the implementation and links it to the [Worker ABI v1 adapter](WORKER-ABI.md).
- A JavaScript or TypeScript service declares `runtime = "js"` or
  `runtime = "ts"` and package metadata `js_contract { entry = "service.ts" }`.
  The entry is a regular module-relative `.js`/`.mjs` or `.ts`/`.mts` file
  matching the service runtime. Its named export comes from
  `service.implementation.constructor`. Each worker service has its own
  module directory. The nearest covering `js_workspace { root = "..." }`
  selects its `js_target` with role `development` or `artifact`.
  The target references the workspace and a `js_toolchain` with an exact
  Bun release in `version`.
- Generation publishes `<module>/scenerycontract` beneath a declared
  `managed_generated_roots` entry. Its `index.ts` exports the constructor
  and handler interfaces, operation types, and scoped `service.client`
  clients. It uses the generated TypeScript client's exact codecs, including
  `bigint` for 64-bit integers, exact decimal strings, and optional,
  nullable properties. The constructor can open native database connections
  using deployment-supplied URLs keyed by declared dependency name.
- `scenery check` checks the TypeScript entry with `tsc --noEmit` and
  bundles each JavaScript or TypeScript module to verify syntax and imports
  without running application code. Development replaces only the worker
  whose module build inputs changed. The artifact target embeds the JavaScript
  and Bun runtime in a per-module executable in the Host's portable bundle.
  Bundle execution requires the build platform and architecture;
  `scenery build --oci` builds a Linux image instead (section 8).
- A Python service declares `runtime = "python"` and package metadata
  `python_contract { entry = "service.py" }`. The entry is a regular
  module-relative `.py` file whose top-level callable matches
  `service.implementation.constructor`. Each Python service has its own
  module directory. The nearest covering `python_workspace { root = "..." }`
  selects its `python_target` with role `development` or `artifact`, referencing
  the workspace and a `python_toolchain` with an exact CPython `version` (for
  example `"3.14.6"`; the compiler requires an exact release version). Generation publishes `<module>/scenerycontract`
  beneath a declared `managed_generated_roots` entry with typed frozen
  dataclasses, `Service` protocol, exact wire codecs, pure-stdlib Worker ABI v1
  HTTP/2 SDK, and deterministic `_build.py` zipapp packager. `uv` resolves the
  pinned interpreter (syncing `.venv` when `pyproject.toml` is present).
  `scenery check` runs syntax/AST constructor verification and any workspace
  `.venv/bin/{ty,pyright,mypy}` checker; development replaces only the worker
  whose module inputs changed.
- A host bundle links each Go service from the `go_target` its build
  selects: the target named by `scenery build --target`, otherwise the target
  with role `artifact`, or `development` for `scenery up` and
  `scenery build --development`.
- `service.runtime` selects the implementation adapter and contributes to the
  implementation revision. Service declarations keep the same contract
  revision when only the implementation runtime changes.

## 5. HTTP Contract & Neutrality

- HTTP bindings map path parameters (including terminal path tails), query
  parameters, headers, cookies, and JSON bodies into typed `operation.input`,
  and map declared `result` / `error` variants to HTTP status codes, headers,
  cookies, and response bodies.
- `auto_bind = true` fills in the input mappings a binding leaves out:
  - Each unmapped `{param}` or path tail binds to the input field of the
    same name.
  - With no explicit `body`, the remaining input fields bind to a JSON body
    for `POST`, `PUT`, and `PATCH`. For `GET`, `DELETE`, and `HEAD` they
    bind to query parameters named by their wire names, when the field types
    allow it.
  - Authored mappings always win. Bindings without `auto_bind` are left
    unchanged.
- `rate_limit { per_minute = N; burst = M; key = "user" | "tenant" |
  "api_key" | "ip" }` adds an in-memory token bucket, one per binding and
  key, in each Host process. `per_minute` and `burst` range from 1 to
  1000000. `burst` defaults to `per_minute`. `key` defaults to `user`, or
  to `ip` under public authorization. Anonymous bindings accept only
  `key = "ip"`, and an IP limit runs before authentication. The
  client IP comes from `X-Forwarded-For` only when the request arrives
  through a trusted proxy. A rejected request gets `429` with
  `Retry-After` and the `admission.rate_limited` problem.
- End-user HTTP surfaces (URLs, headers, cookies, bodies, errors, emitted
  OpenAPI 3.1.1 specifications, and generated browser clients/assets) MUST NOT
  contain `"scenery"` (case-insensitive).
- Generated TypeScript clients automatically replay replayable requests once on
  `401` when `authentication.authorization` is a function (calling it with
  `{ forceRefresh: true }`), and export a brand-neutral browser authentication
  helper (`createBrowserAuth`, `createReauthorizingFetch`) covering
  single-flight refresh, cross-tab Web Locks + BroadcastChannel coordination,
  401 replay, and principal-change hooks.
- `scenery openapi` and `scenery generate openapi` project declared
  `http_gateway` bindings (including exact scalar wire schemas, multipart
  uploads, binary streams, SSE `stream_out` event streams, and standard failure
  responses) into deterministic, brand-neutral OpenAPI 3.1.1 JSON or YAML
  documents correlated with each gateway's `openapi_revision`.
- Errors use checked diagnostic codes: `SCN8xxx` for request/client failures;
  `SCN9xxx` for internal failures (sanitized message + opaque report token
  inspectable via `scenery inspect report <token> -o json` and replayable via
  `scenery replay <token> [--emit-test] -o json`).

## 6. Generated TypeScript Clients & UI

- `typescript_client` targets emit typed ESM `fetch` clients matching declared
  `http_gateway` bindings, exact wire codecs, retry policies, brand-neutral
  `ProblemError`/`unwrap`/`client.orThrow` ergonomics, and optional
  `dev-runtime.ts` (development RPC) and React page adapters (`@scenery/ui`
  Astryx + StyleX catalog).
- Each module with HTTP bindings also gets its own client in
  `services/<module>.ts` (for example `createProjectsClient`). It contains
  only that module's operations and types and does not import the full
  `client.ts`, so bundlers can drop unused services.
- `auth.ts` exports `createStandardAuthClient`, a typed client for the
  standard `/auth/*` routes:
  - `me`, `logout`, `switchOrganization`;
  - members and invites: `listMembers`, `createInvite`, `acceptInvite`,
    `updateMemberRole`, `disableMember`;
  - API keys: `listApiKeys`, `createApiKey`, `revokeApiKey`;
  - `issueMediaAccess`;
  - operator step-up with per-tab PKCE S256: `startOperatorMode`,
    `completeOperatorStepUpFromHash`, `stopOperatorMode`.

  Switching organization, accepting an invite, or `setSession` cannot
  replace an operator session.
- The generated runtime keeps a caller-supplied `Content-Type` on bytes and
  multipart bodies. It passes non-network errors thrown by a custom `fetch`
  (for example, an application `Error` subclass) through unchanged.
- Generated outputs live only beneath `workspace.managed_generated_roots` and
  are published atomically via `internal/workspacetx`.
- A frontend can declare `adapter = "vite"` and `mode = "static"` in
  `.scenery.json`. `scenery up` proxies Vite with same-origin HMR and APIs.
  The environment's `serve = "production"` setting and a production host
  bundle serve the built tree through the same static handler.
  An application serves only that root frontend, at its own origin: `scenery up`
  rejects any other frontend the environment serves instead of starting without
  it.

## 7. Revisions & Machine Envelopes

- `workspace_revision`: exact authored workspace snapshot (excluding managed
  generated outputs).
- `contract_revision` / `service_contract_revision`: canonical hash of
  contract-domain resources.
- `implementation_revision`: binds build inputs, toolchain, and target context.
- CLI JSON responses use strict `scenery.cli` / `scenery.cli.event` envelopes
  (`docs/schemas/scenery.cli.schema.json`) carrying exact `spec_revision`,
  `schema_revision`, `producer`, and structured `diagnostics`.

## 8. Production Host

`scenery build` writes a bundle that starts as
`<bundle>/scenery-kernel --listen <host:port> [--config <file>]`. `--listen`
falls back to `--port <port>` (loopback), `SCENERY_LISTEN_ADDR`, and
`127.0.0.1:4000`; a container binds `0.0.0.0:4000`. Setting
`SCENERY_LISTEN_NETWORK=unix` binds a Unix domain socket instead, requiring an
absolute socket path in `--listen` or `SCENERY_LISTEN_ADDR`. In production,
browser CORS origins are allowed only when listed as a comma-separated list in
`SCENERY_CORS_ALLOW_ORIGINS`.

- **Configuration.** The runtime configuration snapshot
  (`kind = "scenery.config.snapshot"`, at most 4 MiB) comes from `--config`,
  `SCENERY_CONFIG_FILE`, or the inherited descriptor named by
  `SCENERY_CONFIG_SNAPSHOT_FD`, in that order; naming both a file and a
  descriptor is an error. Any value may be `{"$env": "NAME"}`: the Host
  substitutes the variable's text, or its bytes for an entry of `secrets`.
  An unreadable or malformed snapshot or an unset variable stops the Host
  before any worker starts.
- **Storage.** `SCENERY_STORAGE_CONFIG` stores have `kind` `local`, `proxy`,
  or `s3`. An `s3` store names `region` and `bucket`, optionally `endpoint`
  (an http or https origin; default `https://s3.<region>.amazonaws.com`),
  `prefix`, `path_style` (default true with an `endpoint`), and
  `access_key_id`, `secret_access_key`, `session_token`, which fall back to
  the standard `AWS_*` variables and accept `{"$env": "NAME"}`. Requests are
  signed with AWS Signature Version 4. Objects live under
  `<prefix><store>/shared/` or, tenant-scoped,
  `<prefix><store>/tenants/<base64url(tenant)>/`. Writes upload a signed
  payload digest and honor `If-Match` and `If-None-Match: *`; deletes check
  preconditions against the current version first; user metadata travels as
  one `x-amz-meta-metadata` value (the backend's metadata limit applies).
  Listing entries omit `content_type` and `sha256`; a read returns both.
- **Telemetry.** A development Host exports to its worktree's loopback
  Victoria. A production Host exports OTLP/HTTP protobuf to
  `OTEL_EXPORTER_OTLP_ENDPOINT` with `/v1/traces`, `/v1/logs`, and
  `/v1/metrics` appended, or to the per-signal
  `OTEL_EXPORTER_OTLP_<SIGNAL>_ENDPOINT` as given, sending the URL-encoded
  `OTEL_EXPORTER_OTLP_HEADERS`. URLs must be http or https without
  credentials. Delivery is queued and drops records when the queue is full;
  stopping flushes the queue within 5 seconds.
- **Schedules.** Slots are the UTC instants a schedule's `every` divides.
  With `DATABASE_URL`, replicas claim each slot in
  `scenery.schedule_slots` and run it once between them; `skip`, `replace`,
  and `queue` runs hold a 30-second lease renewed every 10 seconds, so a
  crashed replica's run expires instead of blocking its schedule, a stopping
  Host releases its leases, and `replace` ends the leased run it supersedes. Claims older than a day are
  pruned. Without a database the Host schedules alone, in memory, and an
  unavailable database skips a slot rather than risk running it twice.
- **Images.** `scenery build --oci <image> [--platform linux/amd64|linux/arm64]`
  cross-compiles Go services with cgo disabled from the selected `go_target`
  (a `platform = "host"` target adopts the image platform) and Bun services
  for the platform, then writes a two-stage Dockerfile whose Debian 12
  builder stage compiles the Host and Rust services, installs pinned Linux
  CPython interpreters and packages Python workers via `uv`, and seals their
  digests into the manifest. The `gcr.io/distroless/cc-debian12` runtime stage
  runs `/app/scenery-kernel --listen 0.0.0.0:4000` as user 65532. `--oci-context
  <dir>` writes the reproducible context instead of building it with Docker
  Buildx.
