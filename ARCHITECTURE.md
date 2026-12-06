# Scenery architecture

An application declares its resources in `.scn`. The compiler resolves a graph, generators project it into worker contracts, and the Rust host serves the resulting bundle. To trace a change, start on the side of the process boundary that owns it.

| Question | Authority |
| --- | --- |
| Which declarations and references are valid? | [Language catalog](internal/spec/source_schemas.go), [compiler](internal/compiler) |
| What changes a service's identity? | [Revision projections](internal/compiler/revisions.go), [revision cases](internal/compiler/revisions_test.go) |
| How are generated files published and recovered? | [Publication](internal/workspacetx/publish.go), [recovery cases](internal/workspacetx/publication_recovery_test.go) |
| What does the host load and supervise? | [Bundle schema](docs/schemas/scenery.worker-bundle.schema.json), [supervisor](sdk/rust/scenery-kernel/src/supervisor.rs) |
| Which packages may depend on one another? | [Dependency and import checks](scripts/verify/harness_arch.go) |
| Who owns worktree resources? | [Worktree acceptance probe](scripts/verify/harness_self_worktree_runtime.go), [ownership checks](internal/agent) |

Follow a working service through the [polyglot application](testdata/apps/polyglot) and the [worker protocol](docs/spec/WORKER-ABI.md).
