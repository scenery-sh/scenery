import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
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
