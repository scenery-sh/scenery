import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { createValidator } from "../../.scenery/wasm-validator/validator.mjs";

const dir = new URL("../../.scenery/wasm-validator/", import.meta.url);
const wasm = readFileSync(new URL("validator.wasm", dir));
const contract = readFileSync(new URL("contract.json", dir));
const validator = await createValidator(wasm, contract);

test("the compiled quote shape enforces the Host wire representation", () => {
  assert.deepEqual(WebAssembly.Module.imports(new WebAssembly.Module(wasm)), []);
  assert.equal(validator.revision, JSON.parse(contract).contract_revision);
  const quote = (raw) => validator.normalize("pricing/record/quote_input", raw);
  assert.equal(quote('{"note":null,"amount":"9007199254740993"}'),
    '{"amount":"9007199254740993","note":null}');
  for (const raw of [
    '{"amount":42}', '{"amount":"9223372036854775808"}', '{"amount":"01"}',
    '{"amount":"42","currency":"CZK"}', '{"amount":"42","note":true}', '{}',
  ]) assert.throws(() => quote(raw), Error, raw);
  assert.throws(() => validator.normalize("unknown", '"text"'), /unknown named type/);
  assert.equal(quote('{"amount":"42"}'), '{"amount":"42"}');
});

test("exact JSON preserves numeric tokens and rejects invalid wire bytes", () => {
  assert.equal(validator.canonicalize('{"z":9.007199254740993e15,"a":1.2300}'),
    '{"a":1.23,"z":9007199254740993}');
  assert.throws(() => validator.canonicalize('{"a":1,"\\u0061":2}'), /duplicate/);
  assert.throws(() => validator.canonicalize(Uint8Array.of(34, 255, 34)));
  assert.throws(() => validator.canonicalize('"\ud800"'));
  const long = JSON.stringify("ž".repeat(160_000));
  assert.equal(validator.canonicalize(long), long);
  assert.equal(validator.canonicalize("-0"), "0");
});

test("the standalone playground embeds its contract and validates without a server", async () => {
  const page = readFileSync(new URL("playground.html", dir), "utf8");
  assert.match(page, /connect-src 'none'/);
  assert.doesNotMatch(page, /<script[^>]*\bsrc=/i);
  const scripts = [...page.matchAll(/<script[^>]*>([\s\S]*?)<\/script>/g)].map(match => match[1]);
  assert.equal(scripts.length, 4);
  const [binary, snapshot, source] = scripts;
  assert.ok(Buffer.from(binary, "base64").equals(wasm));
  assert.ok(Buffer.from(snapshot, "base64").equals(contract));
  const type = JSON.parse(contract).operations["pricing/operation/quote"];
  assert.equal(type, "pricing/record/quote_input");

  // Run the exact embedded module with an isolated message port in Node and Bun.
  const messages = [];
  const folder = mkdtempSync(join(tmpdir(), "scenery-playground-"));
  const module = "const self = {};\n" + source + "\nexport default self;";
  const path = join(folder, "worker.mjs");
  let worker;
  try {
    writeFileSync(path, module);
    worker = (await import(path)).default;
  } finally {
    rmSync(folder, { recursive: true, force: true });
  }
  worker.postMessage = message => messages.push(message);
  const send = async data => {
    await worker.onmessage({ data });
    return messages.shift();
  };
  assert.deepEqual(await send({ wasm, contract }), { ready: true });
  assert.ok((await send({ id: 1, type, input: '{"amount":2}' })).error);
  assert.deepEqual(await send({ id: 2, type, input: '{"amount":"9007199254740993"}' }),
    { id: 2, output: '{"amount":"9007199254740993"}' });
  assert.ok((await send({ id: 3, type: "", input: '{"a":1,"a":2}' })).error);
});
