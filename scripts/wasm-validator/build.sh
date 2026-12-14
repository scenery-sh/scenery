#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 ]]; then
  echo "Usage: ./scripts/wasm-validator/build.sh APP" >&2
  exit 2
fi
app="$(cd "$1" && pwd)"
cd "$(dirname "$0")/../.."
out=.scenery/wasm-validator
mkdir -p "$out"
stage="$(mktemp -d .scenery/wasm-stage.XXXXXXXX)"
trap 'rm -rf "$stage"' EXIT

go run ./scripts/wasm-validator "$app" > "$stage/contract.json"
cargo build --manifest-path sdk/rust/scenery-validator/Cargo.toml --locked \
  --profile validator --target wasm32-unknown-unknown --target-dir .scenery/wasm-target
cp .scenery/wasm-target/wasm32-unknown-unknown/validator/scenery_validator.wasm "$stage/validator.wasm"
cp scripts/wasm-validator/validator.mjs "$stage/"
mv "$stage"/{validator.wasm,validator.mjs,contract.json} "$out/"
echo "Offline validator ready in $out"
