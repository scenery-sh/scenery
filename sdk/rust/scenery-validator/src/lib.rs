//! Single-caller Wasm adapter for the Host's exact JSON and named wire types.
//! No imports, worker startup, or application code.
#![cfg(target_arch = "wasm32")]

use std::cell::RefCell;

use anyhow::{Result, ensure};

// Compile the same modules as the native Host without its transport dependencies.
#[path = "../../scenery-kernel/src/json.rs"]
mod json;
#[allow(dead_code)]
#[path = "../../scenery-kernel/src/policy.rs"]
mod policy;
#[allow(dead_code)]
#[path = "../../scenery-kernel/src/values.rs"]
mod values;

#[derive(serde::Deserialize)]
struct Contract {
    contract_revision: String,
    types: values::Types,
}

#[derive(Default)]
struct Validator {
    input: Vec<u8>,
    output: String,
    types: values::Types,
}

thread_local! {
    static VALIDATOR: RefCell<Validator> = RefCell::default();
}

// JS copies into this buffer before each call. Views must not outlive the next call.
#[unsafe(no_mangle)]
pub extern "C" fn prepare(size: u32) -> *mut u8 {
    VALIDATOR.with_borrow_mut(|v| {
        if size > 8 << 20 {
            return std::ptr::null_mut();
        }
        v.input.resize(size as usize, 0);
        v.input.as_mut_ptr()
    })
}

// A nonnegative length is success. A negative length addresses an error message.
fn run(action: impl FnOnce(&mut Validator) -> Result<String>) -> i32 {
    VALIDATOR.with_borrow_mut(|v| {
        let (output, sign) = match action(v) {
            Ok(text) => (text, 1),
            Err(error) => (error.to_string(), -1),
        };
        v.output = output;
        sign * v.output.len() as i32
    })
}

#[unsafe(no_mangle)]
pub extern "C" fn result() -> *const u8 {
    VALIDATOR.with_borrow(|v| v.output.as_ptr())
}

#[unsafe(no_mangle)]
pub extern "C" fn load_types() -> i32 {
    run(|v| {
        v.types.clear();
        let contract: Contract = serde_json::from_slice(&v.input)?;
        ensure!(
            !contract.contract_revision.is_empty(),
            "missing contract revision"
        );
        v.types = contract.types;
        Ok(contract.contract_revision)
    })
}

#[unsafe(no_mangle)]
pub extern "C" fn canonicalize() -> i32 {
    run(|v| values::encode_exact(&values::parse(&v.input)?))
}

#[unsafe(no_mangle)]
pub extern "C" fn normalize(name_len: u32) -> i32 {
    run(|v| {
        ensure!(name_len as usize <= v.input.len(), "missing type name");
        let (name, raw) = v.input.split_at(name_len as usize);
        let name = std::str::from_utf8(name)?;
        ensure!(v.types.contains_key(name), "unknown named type");
        let value = values::normalize(&v.types, name, values::parse(raw)?)?;
        Ok(values::encode(&value))
    })
}
