# Scenery specification

Use a compiled application to see how declarations combine. The [polyglot fixture](../../testdata/apps/polyglot) exercises all supported worker languages. The [webhook inbox](../../examples/webhook-inbox/README.md) follows one request from admission to durable delivery.

## 1. Files & Graph Model

The [configuration schema](../schemas/scenery.config.schema.json) describes `.scenery.json`. The [source schema](../../internal/spec/source_schemas.go) and [attribute types](../../internal/spec/source_schema_attribute_types.go) describe declarations. See [module default precedence](../../internal/compiler/module_defaults_test.go) and [provider locks](../../internal/compiler/provider_lock.go) for composition.

## 2. Core Kernel

Start with an operation and follow the binding that admits the request. The [effective HTTP graph](../../internal/compiler/http_effective.go) and [durable lifecycle](../../sdk/rust/scenery-kernel/src/durable_lifecycle.rs) determine its execution.

### Domain events

[Declaration checks](../../internal/compiler/domain_events_validate_test.go) cover publishers and subscriptions. [Event delivery](../../sdk/rust/scenery-kernel/src/events.rs) implements authorization, fan-out and deduplication.

## 3. Types & Canonical Wire Format

See the [compiler's scalar and composite types](../../internal/compiler/typecheck.go), [wire conformance vectors](../../internal/contract/testdata/worker-wire-v1.json), and [bounded integer and exact JSON cases](../../internal/contract/contract_wire_test.go). For optional fields, compare the absent and explicit-null examples in the vectors.

## 4. Implementation ABI

The [Go contract generator](../../internal/generate/generate_go_contract_api.go) and [handler analysis](../../internal/parse/analysis.go) define the handler interface. Compare the [polyglot service implementations](../../testdata/apps/polyglot) and the [Worker ABI](WORKER-ABI.md) when adding another adapter.

## 5. HTTP Contract & Neutrality

The [automatic binding cases](../../internal/compiler/http_autobind_test.go) cover inferred request mappings. See [policy validation](../../internal/compiler/rate_limit_and_auth_scheme_test.go), [OpenAPI projection tests](../../internal/openapiprojection/project_test.go) and the [diagnostic catalog](../../internal/spec/diagnostics_catalog.go) for the public contract.

## 6. Generated TypeScript Clients & UI

Run the [client behavior cases](../../internal/generate/testdata/typescript_client_ergonomics.test.ts) against the [generated client](../../examples/webhook-inbox/client/generated). The [catalog typecheck](../../internal/generate/testdata/tsconfig.catalog.json) checks UI components.

## 7. Revisions & Machine Envelopes

[Revision cases](../../internal/compiler/revisions_test.go) distinguish changes to contracts and implementations. [Response schemas](../schemas) and the [payload revision check](../../internal/machine/payload_identity_test.go) define machine output.

## 8. Production Host

The [bundle manifest](../schemas/scenery.worker-bundle.schema.json) describes the deployed artifact. For operator settings, see the [environment registry](../environment.registry.json), [configuration loader](../../sdk/rust/scenery-kernel/src/config.rs), [object storage](../../sdk/rust/scenery-kernel/src/s3_storage.rs), [OTLP exporter](../../sdk/rust/scenery-kernel/src/otlp.rs), [schedule slot ownership](../../sdk/rust/scenery-kernel/src/schedule_slots.rs) and [OCI builder](../../cmd/scenery/build_oci.go).
