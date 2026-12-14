
// Appended to validator.mjs in the standalone playground worker.
let validator;
self.onmessage = async ({ data }) => {
  const { id, type, input } = data;
  try {
    if (data.wasm) {
      validator = await createValidator(data.wasm, data.contract);
      self.postMessage({ ready: true });
      return;
    }
    const output = type ? validator.normalize(type, input) : validator.canonicalize(input);
    self.postMessage({ id, output });
  } catch (error) {
    self.postMessage({ id, error: error.message });
  }
};
