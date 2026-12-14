const element = id => document.getElementById(id);
const bytes = id => Uint8Array.from(atob(element(id).textContent), c => c.charCodeAt(0));
const picker = element("operation");
const editor = element("input");
const reset = element("reset");
const badge = element("status");

function show(state, message, output = "") {
  badge.dataset.state = state;
  badge.textContent = message;
  element("heading").textContent = state === "invalid" ? "Validation error" : "Normalized JSON";
  element("output").textContent = output;
}

function start() {
  const wasm = bytes("wasm");
  const contract = bytes("contract");
  // Only for the picker and hints. The worker always reads the original bytes.
  const { types, operations, contract_revision } = JSON.parse(new TextDecoder().decode(contract));
  element("revision").textContent = contract_revision;
  function choices(label, entries) {
    if (!entries.length) return;
    const group = document.createElement("optgroup");
    group.label = label;
    for (const [name, type] of entries) group.append(new Option(name, type));
    picker.append(group);
  }
  choices("Operations", Object.entries(operations));
  choices("Named types", Object.keys(types).map(name => [name, name]));
  picker.append(new Option("Any JSON · syntax and canonicalization only", ""));

  function example(type, depth = 0) {
    if (depth > 5 || type.startsWith("nullable(")) return null;
    if (type.startsWith("list(")) return [];
    if (type.startsWith("map(")) return {};
    const shape = types[type];
    if (shape?.Kind === "record") {
      return Object.fromEntries((shape.Fields ?? []).filter(f => !f.Type.startsWith("optional("))
        .map(f => [f.Name, example(f.Type, depth + 1)]));
    }
    if (shape?.Kind === "enum") return shape.Values[0];
    if (type === "bool") return false;
    if (["int64", "uint64", "decimal"].includes(type)) return "0";
    if (/^(u?int|float)/.test(type)) return 0;
    return "";
  }

  const url = URL.createObjectURL(new Blob([element("worker").textContent], { type: "text/javascript" }));
  const worker = new Worker(url, { type: "module" });
  let sequence = 0;
  let timer;
  const drafts = new Map();
  let selected = -1;
  function validate() {
    clearTimeout(timer);
    const id = ++sequence;
    show("pending", "Checking…");
    timer = setTimeout(() => {
      worker.postMessage({ id, type: picker.value, input: editor.value });
    }, 100);
  }
  function select() {
    if (selected !== -1) drafts.set(selected, editor.value);
    selected = picker.selectedIndex;
    const type = picker.value;
    const shape = types[type];
    element("shape").textContent = type || "Any JSON";
    element("schema").textContent = shape?.Kind === "record"
      ? (shape.Fields ?? []).map(f => f.Name + "   " + f.Type).join("\n") || "Empty record"
      : shape ? JSON.stringify(shape, null, 2) : "No named type constraints.";
    editor.value = drafts.get(selected) ?? JSON.stringify(type ? example(type) : {}, null, 2);
    validate();
  }
  function fail(message) {
    clearTimeout(timer);
    URL.revokeObjectURL(url);
    worker.terminate();
    picker.disabled = editor.disabled = reset.disabled = true;
    show("invalid", "Validator unavailable", message);
  }
  worker.onerror = event => fail(event.message || "Unable to start the local Wasm worker.");
  worker.onmessage = ({ data }) => {
    if (data.ready) {
      URL.revokeObjectURL(url);
      picker.disabled = editor.disabled = reset.disabled = false;
      picker.onchange = select;
      editor.oninput = validate;
      reset.onclick = () => {
        drafts.delete(selected);
        selected = -1;
        select();
        editor.focus();
      };
      select();
    } else if (data.id === undefined) {
      fail(data.error);
    } else if (data.id === sequence) {
      if (data.error) show("invalid", "Invalid", data.error);
      else show("valid", "Valid", data.output);
    }
  };
  worker.postMessage({ wasm, contract }, [wasm.buffer, contract.buffer]);
}

try {
  start();
} catch (error) {
  show("invalid", "Validator unavailable", error.message);
}
