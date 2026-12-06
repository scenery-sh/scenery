# Contributing to Scenery

Build a checkout-local CLI with `go build -o .scenery/harness/bin/scenery ./cmd/scenery`. See [the toolchain manifest](scenery.toolchain.json) and [Rust toolchain](rust-toolchain.toml) for dependencies.

Run the repository verifier after changing source. For a documentation-only change, add `--quick`.

```sh
go run ./scripts/verify --summary --write
cat .scenery/harness/agent-context-summary.json
```

The report lists checks for the changed paths and records which ones ran. Include the observed result and any missing evidence when submitting a change.

Follow the [private reporting process](SECURITY.md) for security issues.
