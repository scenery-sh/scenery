# Offline contract validator (experiment)

From the repository root, using the pinned Rust toolchain and Node 22+:

```sh
rustup target add wasm32-unknown-unknown
./scripts/wasm-validator/build.sh testdata/apps/rust-only
node --test scripts/wasm-validator/validator.test.mjs
```

Replace the example directory with another Scenery app to build its own
contract. The build reuses the Host type projection and the kernel's Rust
codec. It writes four files under `.scenery/wasm-validator/`. It does not
start services or change the app's generated clients. Keep the files
private: the schema includes **all** named types, including internal ones,
constraints and defaults. Only load a trusted compiler-produced schema.

## API Playground

Open `.scenery/wasm-validator/playground.html` directly in a modern browser.
This single private file embeds the contract, Wasm and worker. It needs no
server. The page blocks network connections and validates locally after a
100 ms pause in typing. It never invokes an operation.

Choose an operation with a named input or any named type. Enter the complete
wire input, including fields normally supplied by path, query, context or
headers. Examples are starting points and may need editing to meet constraints.
For the sample quote, try `{"amount":42}` and then `{"amount":"42"}`.
Normalized output preserves exact numbers. Drafts are held in memory per
selection until the page closes or reloads. Rebuild to refresh the snapshot.

## JavaScript API

```js
import { readFile } from "node:fs/promises";
import { createValidator } from "./.scenery/wasm-validator/validator.mjs";

const dir = ".scenery/wasm-validator/";
const validator = await createValidator(
  await readFile(dir + "validator.wasm"),
  await readFile(dir + "contract.json"),
);
console.log(validator.revision);
console.log(validator.normalize("pricing/record/quote_input", '{"amount":"42"}'));
console.log(validator.canonicalize('{"id":9007199254740993}'));
```

For a browser worker, pass the Wasm bytes and the raw contract bytes as
`Uint8Array`s. Each instance owns one revision. To compare revisions, create
one instance per snapshot and pass the same bytes to both. Input accepts
UTF-8 bytes or strings. Results are JSON text. Invalid payloads throw.
The 8 MiB input limit includes the type name when normalizing.

This checks named wire values and exact JSON. HTTP binding, authorization,
handler logic and cross-revision compatibility remain separate checks.
Do not parse and reserialize inputs with JavaScript before validation: that
can lose numeric precision or drop duplicate fields.
