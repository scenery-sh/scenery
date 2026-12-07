//! Host-managed symmetric envelope encryption (`/host/v1/crypto/seal` and
//! `/host/v1/crypto/open`).
//!
//! Sealing keys (`crypto.seal_key` and optional `crypto.seal_key_previous`)
//! reside exclusively in the Host configuration snapshot and are never
//! projected to workers. Every sealed envelope binds the ciphertext with
//! length-prefixed AAD covering the calling service address, effective tenant
//! ID, purpose, and caller-supplied AAD.

use base64::{
    Engine,
    engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD},
};
use hyper::{StatusCode, body::Incoming};
use ring::aead::{AES_256_GCM, Aad, LessSafeKey, Nonce, UnboundKey};
use serde::Deserialize;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};

use crate::host::{Fault, Host, Reply, Scope, header, json_reply};
use crate::plan::Service;
use crate::transport;

const ENVELOPE_VERSION: u8 = 1;
const KEY_ID_LEN: usize = 4;
const NONCE_LEN: usize = 12;
const TAG_LEN: usize = 16;
const MIN_ENVELOPE_LEN: usize = 1 + KEY_ID_LEN + NONCE_LEN + TAG_LEN;
const MAX_PLAINTEXT_LEN: usize = 64 << 10;
const MAX_CIPHERTEXT_LEN: usize = MAX_PLAINTEXT_LEN + MIN_ENVELOPE_LEN + 64;
const MAX_REQUEST_BYTES: usize = 128 << 10;
const MAX_PURPOSE_LEN: usize = 128;
const MAX_AAD_LEN: usize = 1024;
const MAX_TENANT_LEN: usize = 128;

#[derive(Deserialize)]
struct SealRequest {
    purpose: String,
    #[serde(default)]
    aad: String,
    #[serde(default)]
    tenant_id: String,
    plaintext: String,
}

#[derive(Deserialize)]
struct OpenRequest {
    purpose: String,
    #[serde(default)]
    aad: String,
    #[serde(default)]
    tenant_id: String,
    ciphertext: String,
}

struct KeyEntry {
    id: [u8; KEY_ID_LEN],
    key: LessSafeKey,
}

struct KeyRing {
    primary: KeyEntry,
    previous: Option<KeyEntry>,
}

pub(crate) async fn serve_seal(
    host: &Host,
    scope: &Scope,
    service: &Service,
    body: Incoming,
) -> Result<Reply, Fault> {
    let raw = transport::read(body, MAX_REQUEST_BYTES)
        .await
        .map_err(|_| Fault::new(400, "invalid_argument", "invalid crypto seal request"))?;
    let req: SealRequest = serde_json::from_slice(&raw)
        .map_err(|_| Fault::new(400, "invalid_argument", "invalid crypto seal request"))?;
    let purpose = validate_purpose(&req.purpose)?;
    validate_aad(&req.aad)?;
    let tenant_id = resolve_tenant(scope, &req.tenant_id)?;
    let plaintext = STANDARD
        .decode(req.plaintext.trim())
        .map_err(|_| Fault::new(400, "invalid_argument", "invalid base64 plaintext"))?;
    if plaintext.len() > MAX_PLAINTEXT_LEN {
        return Err(Fault::new(
            400,
            "invalid_argument",
            "plaintext exceeds maximum size of 64 KiB",
        ));
    }
    let ring = resolve_keyring(&host.configuration, host.development)?;
    let aad = build_aad(&service.address, &tenant_id, purpose, &req.aad);
    let envelope = seal_bytes(&ring.primary, &aad, &plaintext)?;
    let mut reply = json_reply(
        StatusCode::OK,
        &json!({ "ciphertext": STANDARD.encode(envelope) }),
    );
    header(reply.headers_mut(), "cache-control", "no-store");
    Ok(reply)
}

pub(crate) async fn serve_open(
    host: &Host,
    scope: &Scope,
    service: &Service,
    body: Incoming,
) -> Result<Reply, Fault> {
    let raw = transport::read(body, MAX_REQUEST_BYTES)
        .await
        .map_err(|_| Fault::new(400, "invalid_argument", "invalid crypto open request"))?;
    let req: OpenRequest = serde_json::from_slice(&raw)
        .map_err(|_| Fault::new(400, "invalid_argument", "invalid crypto open request"))?;
    let purpose = validate_purpose(&req.purpose)?;
    validate_aad(&req.aad)?;
    let tenant_id = resolve_tenant(scope, &req.tenant_id)?;
    let ciphertext = STANDARD
        .decode(req.ciphertext.trim())
        .map_err(|_| Fault::new(400, "invalid_argument", "ciphertext authentication failed"))?;
    if ciphertext.len() < MIN_ENVELOPE_LEN || ciphertext.len() > MAX_CIPHERTEXT_LEN {
        return Err(Fault::new(
            400,
            "invalid_argument",
            "ciphertext authentication failed",
        ));
    }
    let ring = resolve_keyring(&host.configuration, host.development)?;
    let aad = build_aad(&service.address, &tenant_id, purpose, &req.aad);
    let plaintext = open_bytes(&ring, &aad, &ciphertext)?;
    let mut reply = json_reply(
        StatusCode::OK,
        &json!({ "plaintext": STANDARD.encode(plaintext) }),
    );
    header(reply.headers_mut(), "cache-control", "no-store");
    Ok(reply)
}

fn validate_purpose(purpose: &str) -> Result<&str, Fault> {
    let trimmed = purpose.trim();
    if trimmed.is_empty()
        || trimmed.len() > MAX_PURPOSE_LEN
        || !trimmed.bytes().all(|b| (0x20..=0x7e).contains(&b))
    {
        return Err(Fault::new(
            400,
            "invalid_argument",
            "crypto purpose must be 1 to 128 printable ASCII characters",
        ));
    }
    Ok(trimmed)
}

fn validate_aad(aad: &str) -> Result<(), Fault> {
    if aad.len() > MAX_AAD_LEN || aad.as_bytes().contains(&0) {
        return Err(Fault::new(
            400,
            "invalid_argument",
            "crypto aad must be at most 1024 bytes without NUL bytes",
        ));
    }
    Ok(())
}

fn resolve_tenant(scope: &Scope, requested: &str) -> Result<String, Fault> {
    let requested = requested.trim();
    if requested.len() > MAX_TENANT_LEN || requested.chars().any(char::is_control) {
        return Err(Fault::new(
            400,
            "invalid_argument",
            "crypto tenant_id is invalid",
        ));
    }
    if let Some(principal) = scope.call.principal.as_ref() {
        let principal_tenant = principal.tenant.trim();
        if !principal_tenant.is_empty() {
            if !requested.is_empty() && requested != principal_tenant {
                return Err(Fault::new(
                    403,
                    "permission_denied",
                    "cannot override authenticated tenant for crypto operation",
                ));
            }
            return Ok(principal_tenant.to_owned());
        }
    }
    Ok(requested.to_owned())
}

fn resolve_keyring(config: &Value, development: bool) -> Result<KeyRing, Fault> {
    let primary_bytes = match decode_configured_key(config, "crypto.seal_key")? {
        Some(bytes) => bytes,
        None => {
            if !development {
                return Err(Fault::new(
                    503,
                    "unavailable",
                    "crypto.seal_key is not configured",
                ));
            }
            derive_dev_key(config)
        }
    };
    let primary = build_key_entry(&primary_bytes)?;
    let previous = match decode_configured_key(config, "crypto.seal_key_previous")? {
        Some(bytes) => Some(build_key_entry(&bytes)?),
        None => None,
    };
    Ok(KeyRing { primary, previous })
}

/// Seals a host-internal auth secret (such as a per-tenant OIDC client secret
/// or a durable auth delivery outbox payload) with AES-256-GCM bound to
/// `(tenant_id, purpose, aad)`. Uses `crypto.seal_key`, `auth.token_cipher_key`,
/// or a domain-separated key derived from `auth.jwt_secret` (and in dev mode,
/// the deterministic dev seed).
pub(crate) fn seal_auth_secret(
    config: &Value,
    development: bool,
    tenant_id: &str,
    purpose: &str,
    aad: &str,
    plaintext: &[u8],
) -> Result<Vec<u8>, Fault> {
    let entries = resolve_auth_key_entries(config, development)?;
    let full_aad = build_aad("framework/auth", tenant_id, purpose, aad);
    seal_bytes(&entries[0], &full_aad, plaintext)
}

/// Opens a host-internal auth secret previously sealed with `seal_auth_secret`,
/// trying primary and rotation fallback keys.
pub(crate) fn open_auth_secret(
    config: &Value,
    development: bool,
    tenant_id: &str,
    purpose: &str,
    aad: &str,
    ciphertext: &[u8],
) -> Result<Vec<u8>, Fault> {
    let entries = resolve_auth_key_entries(config, development)?;
    let full_aad = build_aad("framework/auth", tenant_id, purpose, aad);
    let auth_failed = || Fault::new(400, "invalid_argument", "ciphertext authentication failed");
    if ciphertext.len() < MIN_ENVELOPE_LEN || ciphertext[0] != ENVELOPE_VERSION {
        return Err(auth_failed());
    }
    let key_id = &ciphertext[1..1 + KEY_ID_LEN];
    let nonce_bytes = &ciphertext[1 + KEY_ID_LEN..1 + KEY_ID_LEN + NONCE_LEN];
    let body = &ciphertext[1 + KEY_ID_LEN + NONCE_LEN..];
    for candidate in &entries {
        if candidate.id != key_id {
            continue;
        }
        let nonce = Nonce::try_assume_unique_for_key(nonce_bytes).map_err(|_| auth_failed())?;
        let mut buf = body.to_vec();
        if let Ok(plain) = candidate.key.open_in_place(nonce, Aad::from(&full_aad), &mut buf) {
            return Ok(plain.to_vec());
        }
    }
    Err(auth_failed())
}

fn resolve_auth_key_entries(config: &Value, development: bool) -> Result<Vec<KeyEntry>, Fault> {
    let mut raw_keys: Vec<[u8; 32]> = Vec::new();
    for secret_key in ["crypto.seal_key", "auth.token_cipher_key", "crypto.seal_key_previous"] {
        if let Some(bytes) = decode_configured_key(config, secret_key)?
            && !raw_keys.contains(&bytes)
        {
            raw_keys.push(bytes);
        }
    }
    if let Some(jwt_derived) = derive_jwt_auth_box_key(config)
        && !raw_keys.contains(&jwt_derived)
    {
        raw_keys.push(jwt_derived);
    }
    if raw_keys.is_empty() {
        if !development {
            return Err(Fault::new(
                503,
                "unavailable",
                "auth encryption key is not configured",
            ));
        }
        raw_keys.push(derive_dev_key(config));
    }
    raw_keys.iter().map(build_key_entry).collect()
}

fn derive_jwt_auth_box_key(config: &Value) -> Option<[u8; 32]> {
    let encoded = config["secrets"]["auth.jwt_secret"].as_str()?;
    let raw = STANDARD.decode(encoded).ok()?;
    let trimmed = match std::str::from_utf8(&raw) {
        Ok(text) => text.trim().as_bytes(),
        Err(_) => raw.trim_ascii(),
    };
    if trimmed.is_empty() {
        return None;
    }
    let mut hasher = Sha256::new();
    hasher.update(b"scenery:auth-secret-box:v1:");
    hasher.update(trimmed);
    let digest = hasher.finalize();
    let mut out = [0u8; 32];
    out.copy_from_slice(&digest);
    Some(out)
}

fn decode_configured_key(config: &Value, key: &str) -> Result<Option<[u8; 32]>, Fault> {
    let Some(encoded) = config["secrets"][key].as_str() else {
        return Ok(None);
    };
    if encoded.trim().is_empty() {
        return Ok(None);
    }
    let raw = STANDARD.decode(encoded).map_err(|_| {
        Fault::new(
            500,
            "internal",
            "crypto sealing key configuration secret is malformed",
        )
    })?;
    if raw.is_empty() {
        return Ok(None);
    }
    if raw.len() == 32 {
        let mut out = [0u8; 32];
        out.copy_from_slice(&raw);
        return Ok(Some(out));
    }
    let text = std::str::from_utf8(&raw).map_err(|_| {
        Fault::new(
            500,
            "internal",
            "crypto sealing key must be 32 raw bytes, base64, or 64-char hex",
        )
    })?;
    let trimmed = text.trim();
    if trimmed.is_empty() {
        return Ok(None);
    }
    let decoded = decode_hex_32(trimmed)
        .ok()
        .or_else(|| STANDARD.decode(trimmed).ok().filter(|v| v.len() == 32))
        .or_else(|| {
            URL_SAFE_NO_PAD
                .decode(trimmed)
                .ok()
                .filter(|v| v.len() == 32)
        })
        .ok_or_else(|| {
            Fault::new(
                500,
                "internal",
                "crypto sealing key must decode to 32 bytes (base64 or hex)",
            )
        })?;
    let mut out = [0u8; 32];
    out.copy_from_slice(&decoded);
    Ok(Some(out))
}

fn decode_hex_32(text: &str) -> Result<Vec<u8>, ()> {
    if text.len() != 64 {
        return Err(());
    }
    let bytes = text.as_bytes();
    let mut out = Vec::with_capacity(32);
    for pair in bytes.as_chunks::<2>().0 {
        let hi = hex_nibble(pair[0]).ok_or(())?;
        let lo = hex_nibble(pair[1]).ok_or(())?;
        out.push((hi << 4) | lo);
    }
    Ok(out)
}

fn hex_nibble(b: u8) -> Option<u8> {
    match b {
        b'0'..=b'9' => Some(b - b'0'),
        b'a'..=b'f' => Some(b - b'a' + 10),
        b'A'..=b'F' => Some(b - b'A' + 10),
        _ => None,
    }
}

fn derive_dev_key(config: &Value) -> [u8; 32] {
    let seed = config["secrets"]["auth.jwt_secret"]
        .as_str()
        .and_then(|raw| STANDARD.decode(raw).ok())
        .and_then(|bytes| String::from_utf8(bytes).ok())
        .map(|s| s.trim().to_owned())
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| "scenery-local-development-secret".to_owned());
    let digest = Sha256::digest(format!("scenery-dev-crypto-seal-key:{seed}").as_bytes());
    let mut out = [0u8; 32];
    out.copy_from_slice(&digest);
    out
}

fn build_key_entry(raw_key: &[u8; 32]) -> Result<KeyEntry, Fault> {
    let key = UnboundKey::new(&AES_256_GCM, raw_key)
        .map(LessSafeKey::new)
        .map_err(|_| Fault::internal("invalid crypto sealing key"))?;
    let mut hasher = Sha256::new();
    hasher.update(b"scenery-crypto-key-id:");
    hasher.update(raw_key);
    let digest = hasher.finalize();
    let mut id = [0u8; KEY_ID_LEN];
    id.copy_from_slice(&digest[..KEY_ID_LEN]);
    Ok(KeyEntry { id, key })
}

fn build_aad(service: &str, tenant_id: &str, purpose: &str, aad: &str) -> Vec<u8> {
    let parts = [service, tenant_id, purpose, aad];
    let cap = b"scenery-crypto-v1".len() + parts.iter().map(|p| 4 + p.len()).sum::<usize>();
    let mut out = Vec::with_capacity(cap);
    out.extend_from_slice(b"scenery-crypto-v1");
    for part in parts {
        out.extend_from_slice(&(part.len() as u32).to_be_bytes());
        out.extend_from_slice(part.as_bytes());
    }
    out
}

fn seal_bytes(entry: &KeyEntry, aad: &[u8], plaintext: &[u8]) -> Result<Vec<u8>, Fault> {
    let mut raw_nonce = [0u8; NONCE_LEN];
    getrandom::fill(&mut raw_nonce).map_err(Fault::internal)?;
    let mut buf = plaintext.to_vec();
    entry
        .key
        .seal_in_place_append_tag(
            Nonce::assume_unique_for_key(raw_nonce),
            Aad::from(aad),
            &mut buf,
        )
        .map_err(|_| Fault::internal("crypto seal failed"))?;
    let mut envelope = Vec::with_capacity(1 + KEY_ID_LEN + NONCE_LEN + buf.len());
    envelope.push(ENVELOPE_VERSION);
    envelope.extend_from_slice(&entry.id);
    envelope.extend_from_slice(&raw_nonce);
    envelope.extend_from_slice(&buf);
    Ok(envelope)
}

fn open_bytes(ring: &KeyRing, aad: &[u8], envelope: &[u8]) -> Result<Vec<u8>, Fault> {
    let auth_failed = || Fault::new(400, "invalid_argument", "ciphertext authentication failed");
    if envelope.len() < MIN_ENVELOPE_LEN || envelope[0] != ENVELOPE_VERSION {
        return Err(auth_failed());
    }
    let key_id = &envelope[1..1 + KEY_ID_LEN];
    let nonce_bytes = &envelope[1 + KEY_ID_LEN..1 + KEY_ID_LEN + NONCE_LEN];
    let body = &envelope[1 + KEY_ID_LEN + NONCE_LEN..];

    for candidate in std::iter::once(&ring.primary).chain(ring.previous.iter()) {
        if candidate.id != key_id {
            continue;
        }
        let nonce = Nonce::try_assume_unique_for_key(nonce_bytes).map_err(|_| auth_failed())?;
        let mut buf = body.to_vec();
        if let Ok(plain) = candidate.key.open_in_place(nonce, Aad::from(aad), &mut buf) {
            return Ok(plain.to_vec());
        }
    }
    Err(auth_failed())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn config_with_keys(primary: Option<&str>, previous: Option<&str>) -> Value {
        let mut secrets = serde_json::Map::new();
        if let Some(p) = primary {
            secrets.insert("crypto.seal_key".into(), Value::String(STANDARD.encode(p)));
        }
        if let Some(prev) = previous {
            secrets.insert(
                "crypto.seal_key_previous".into(),
                Value::String(STANDARD.encode(prev)),
            );
        }
        json!({ "secrets": Value::Object(secrets) })
    }

    #[test]
    fn seal_open_roundtrip_and_aad_isolation() {
        let key_b64 = STANDARD.encode([0x11u8; 32]);
        let config = config_with_keys(Some(&key_b64), None);
        let ring = resolve_keyring(&config, false).ok().unwrap();

        let aad = build_aad("webhooks/service/webhooks", "tenant-a", "webhook_secret", "ep_1");
        let ct = seal_bytes(&ring.primary, &aad, b"whsec_secret_123").ok().unwrap();
        assert_eq!(ct[0], ENVELOPE_VERSION);

        let pt = open_bytes(&ring, &aad, &ct).ok().unwrap();
        assert_eq!(pt, b"whsec_secret_123");

        // Cross-tenant AAD mismatch fails.
        let other_tenant = build_aad("webhooks/service/webhooks", "tenant-b", "webhook_secret", "ep_1");
        assert!(open_bytes(&ring, &other_tenant, &ct).is_err());

        // Cross-service AAD mismatch fails.
        let other_service = build_aad("billing/service/billing", "tenant-a", "webhook_secret", "ep_1");
        assert!(open_bytes(&ring, &other_service, &ct).is_err());

        // Purpose mismatch fails.
        let other_purpose = build_aad("webhooks/service/webhooks", "tenant-a", "other", "ep_1");
        assert!(open_bytes(&ring, &other_purpose, &ct).is_err());

        // AAD mismatch fails.
        let other_aad = build_aad("webhooks/service/webhooks", "tenant-a", "webhook_secret", "ep_2");
        assert!(open_bytes(&ring, &other_aad, &ct).is_err());

        // Tampering ciphertext fails.
        let mut tampered = ct.clone();
        let last = tampered.len() - 1;
        tampered[last] ^= 0x01;
        assert!(open_bytes(&ring, &aad, &tampered).is_err());
    }

    #[test]
    fn rotation_decrypts_previous_and_seals_with_primary() {
        let old_hex = "22".repeat(32);
        let new_b64 = STANDARD.encode([0x33u8; 32]);
        let old_ring = resolve_keyring(&config_with_keys(Some(&old_hex), None), false).ok().unwrap();
        let aad = build_aad("svc/service/a", "t1", "webhook_secret", "");
        let ct_old = seal_bytes(&old_ring.primary, &aad, b"rotated-secret").ok().unwrap();

        let rotated_ring =
            resolve_keyring(&config_with_keys(Some(&new_b64), Some(&old_hex)), false).ok().unwrap();
        let pt = open_bytes(&rotated_ring, &aad, &ct_old).ok().unwrap();
        assert_eq!(pt, b"rotated-secret");

        let ct_new = seal_bytes(&rotated_ring.primary, &aad, b"fresh-secret").ok().unwrap();
        assert!(open_bytes(&old_ring, &aad, &ct_new).is_err());
        assert_eq!(open_bytes(&rotated_ring, &aad, &ct_new).ok().unwrap(), b"fresh-secret");
    }

    #[test]
    fn production_fails_closed_without_seal_key_while_dev_derives_key() {
        let empty = json!({ "secrets": {} });
        let prod_err = resolve_keyring(&empty, false).err().unwrap();
        assert_eq!(prod_err.status, 503);
        assert_eq!(prod_err.code, "unavailable");

        let dev_ring = resolve_keyring(&empty, true).ok().unwrap();
        let aad = build_aad("svc/service/a", "", "token", "");
        let ct = seal_bytes(&dev_ring.primary, &aad, b"dev-ok").ok().unwrap();
        assert_eq!(open_bytes(&dev_ring, &aad, &ct).ok().unwrap(), b"dev-ok");
    }

    #[test]
    fn aad_encoding_is_length_prefixed_against_boundary_collision() {
        let left = build_aad("svc/a", "t1", "ab", "c");
        let right = build_aad("svc/a", "t1", "a", "bc");
        assert_ne!(left, right);
    }
}
