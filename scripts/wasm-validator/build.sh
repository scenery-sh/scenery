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
# Embed only base64 payloads from the app. No app data becomes executable HTML.
{
  cat scripts/wasm-validator/playground.html
  echo '<script id="wasm" type="application/octet-stream">'
  base64 < "$stage/validator.wasm"
  echo '</script><script id="contract" type="application/octet-stream">'
  base64 < "$stage/contract.json"
  echo '</script><script id="worker" type="text/plain">'
  cat "$stage/validator.mjs" scripts/wasm-validator/worker.mjs
  echo '</script><script type="module">'
  cat scripts/wasm-validator/playground.mjs
  echo '</script></body></html>'
} > "$stage/playground.html"
mv "$stage"/{validator.wasm,validator.mjs,contract.json,playground.html} "$out/"
echo "Offline validator ready in $out. Open $out/playground.html"
