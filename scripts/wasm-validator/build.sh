#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 && ( $# != 2 || ${2:-} != --live ) ]]; then
  echo "Usage: ./scripts/wasm-validator/build.sh APP [--live]" >&2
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
cp internal/playground/validator.mjs "$stage/"
# Embed only base64 payloads from the app. No app data becomes executable HTML.
{
  cat internal/playground/playground.html
  echo '<script id="wasm" type="application/octet-stream">'
  base64 < "$stage/validator.wasm"
  echo '</script><script id="contract" type="application/octet-stream">'
  base64 < "$stage/contract.json"
  echo '</script><script id="worker" type="text/plain">'
  cat "$stage/validator.mjs" internal/playground/worker.mjs
  echo '</script><script type="module">'
  cat internal/playground/playground.mjs
  echo '</script></body></html>'
} > "$stage/playground.html"
mv "$stage"/{validator.wasm,validator.mjs,contract.json,playground.html} "$out/"
echo "Offline validator ready in $out. Open $out/playground.html"
if [[ ${2:-} == --live ]]; then
  mkdir -p "$app/.scenery/playground"
  install -m 600 "$out/validator.wasm" "$app/.scenery/playground/validator.wasm"
  echo "Live Playground enabled for the next scenery up in $app"
fi
