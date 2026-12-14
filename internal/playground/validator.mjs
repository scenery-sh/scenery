// Keep wire data as UTF-8 bytes until the Host codec reads it. In particular,
// parsing the contract in JS would round large numeric field defaults.
const encoder = new TextEncoder();
const decoder = new TextDecoder("utf-8", { fatal: true });

function bytes(value) {
  if (value instanceof Uint8Array) return value;
  if (typeof value !== "string") throw new TypeError("expected text or Uint8Array");
  if (!value.isWellFormed()) throw new TypeError("invalid Unicode");
  return encoder.encode(value);
}

/** Instantiate an independent validator with a trusted, compiler-produced contract. */
export async function createValidator(wasm, contract) {
  const { instance } = await WebAssembly.instantiate(wasm, {});
  const api = instance.exports;
  function invoke(fn, payload, name = "") {
    const input = bytes(payload);
    const prefix = encoder.encode(name);
    const size = prefix.length + input.length;
    if (size > 8 * 1024 * 1024) throw new RangeError("validator input exceeds 8 MiB");
    const ptr = api.prepare(size);
    if (!ptr) throw new RangeError("validator input too large");
    const dest = new Uint8Array(api.memory.buffer, ptr, size);
    dest.set(prefix);
    dest.set(input, prefix.length);
    const length = fn(prefix.length);
    // The call may grow linear memory and detach the input view.
    const result = decoder.decode(new Uint8Array(api.memory.buffer, api.result(), Math.abs(length)));
    if (length < 0) throw new Error(result);
    return result;
  }
  return {
    revision: invoke(api.load_types, contract),
    canonicalize: (input) => invoke(api.canonicalize, input),
    normalize: (name, input) => invoke(api.normalize, input, name),
  };
}
