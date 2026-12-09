use std::collections::BTreeMap;
use std::time::Duration;

use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::abi::Outcome;
use crate::host::{Call, Fault};
use crate::plan::Service;
use crate::values;

const MAX_REPLAY_BYTES: usize = 256 << 10;
const MAX_TRANSCRIPT_ENTRIES: usize = 32;
const MAX_CAPABILITY_BODY_B64_BYTES: usize = 24 << 10; // ~18 KiB raw bytes
const MAX_TRANSCRIPT_TOTAL_BYTES: usize = 128 << 10;

/// Redacted, bounded record of one host capability call made during an
/// invocation (egress fetch, storage operation, or internal binding call).
/// Captured in memory per invocation and persisted only when a failure occurs.
#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
pub(crate) struct RecordedCapability {
    pub kind: String,
    pub target: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub method: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub status: Option<u16>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error_code: Option<String>,
    #[serde(default)]
    pub duration_ms: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub vcr_key: Option<String>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub response_headers: BTreeMap<String, Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub response_body_base64: Option<String>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub response_truncated: bool,
}

#[derive(Default, Debug)]
pub(crate) struct CapabilityTranscript {
    entries: Vec<RecordedCapability>,
    approx_bytes: usize,
    truncated: bool,
}

impl CapabilityTranscript {
    /// Records one redacted outbound egress fetch outcome (including its
    /// deterministic VCR key and a bounded response body snapshot when small).
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn record_egress(
        &mut self,
        redacted_url: String,
        method: &str,
        vcr_key: Option<String>,
        status: Option<u16>,
        response_headers: Option<&BTreeMap<String, Vec<String>>>,
        response_body_b64: Option<&str>,
        error_code: Option<&str>,
        duration: Duration,
    ) {
        let headers = response_headers
            .map(crate::egress_vcr::scrub_response_headers)
            .unwrap_or_default();
        let (body, response_truncated) = match response_body_b64 {
            Some(b64) if b64.len() <= MAX_CAPABILITY_BODY_B64_BYTES => (Some(b64.to_owned()), false),
            Some(_) => (None, true),
            None => (None, false),
        };
        let entry = RecordedCapability {
            kind: "egress.fetch".into(),
            target: redacted_url,
            method: Some(method.to_ascii_uppercase()),
            status,
            error_code: error_code.filter(|c| !c.is_empty()).map(str::to_owned),
            duration_ms: duration.as_millis().min(u64::MAX as u128) as u64,
            vcr_key,
            response_headers: headers,
            response_body_base64: body,
            response_truncated,
        };
        self.push(entry);
    }

    /// Records one host storage capability call without raw payloads or secrets.
    pub(crate) fn record_storage(
        &mut self,
        method: &str,
        path: &str,
        status: Option<u16>,
        error_code: Option<&str>,
        duration: Duration,
    ) {
        let entry = RecordedCapability {
            kind: "storage".into(),
            target: path.to_owned(),
            method: Some(method.to_ascii_uppercase()),
            status,
            error_code: error_code.filter(|c| !c.is_empty()).map(str::to_owned),
            duration_ms: duration.as_millis().min(u64::MAX as u128) as u64,
            vcr_key: None,
            response_headers: BTreeMap::new(),
            response_body_base64: None,
            response_truncated: false,
        };
        self.push(entry);
    }

    /// Records one internal service-to-service binding call or durable enqueue.
    pub(crate) fn record_binding(
        &mut self,
        binding_address: &str,
        enqueue: bool,
        error_code: Option<&str>,
        duration: Duration,
    ) {
        let entry = RecordedCapability {
            kind: if enqueue {
                "durable.enqueue".into()
            } else {
                "binding.invoke".into()
            },
            target: binding_address.to_owned(),
            method: None,
            status: None,
            error_code: error_code.filter(|c| !c.is_empty()).map(str::to_owned),
            duration_ms: duration.as_millis().min(u64::MAX as u128) as u64,
            vcr_key: None,
            response_headers: BTreeMap::new(),
            response_body_base64: None,
            response_truncated: false,
        };
        self.push(entry);
    }

    fn push(&mut self, mut entry: RecordedCapability) {
        if self.entries.len() >= MAX_TRANSCRIPT_ENTRIES {
            self.truncated = true;
            return;
        }
        let mut entry_bytes = estimate_capability_bytes(&entry);
        if self.approx_bytes + entry_bytes > MAX_TRANSCRIPT_TOTAL_BYTES
            && entry.response_body_base64.is_some()
        {
            entry.response_body_base64 = None;
            entry.response_truncated = true;
            entry_bytes = estimate_capability_bytes(&entry);
        }
        if self.approx_bytes + entry_bytes > MAX_TRANSCRIPT_TOTAL_BYTES {
            self.truncated = true;
            return;
        }
        self.approx_bytes += entry_bytes;
        self.entries.push(entry);
    }

    pub(crate) fn snapshot(&self) -> (Vec<RecordedCapability>, bool) {
        (self.entries.clone(), self.truncated)
    }
}

fn estimate_capability_bytes(entry: &RecordedCapability) -> usize {
    let mut size = entry.kind.len()
        + entry.target.len()
        + entry.method.as_ref().map_or(0, String::len)
        + entry.error_code.as_ref().map_or(0, String::len)
        + entry.vcr_key.as_ref().map_or(0, String::len)
        + entry.response_body_base64.as_ref().map_or(0, String::len)
        + 64;
    for (k, vals) in &entry.response_headers {
        size += k.len() + vals.iter().map(String::len).sum::<usize>();
    }
    size
}

#[derive(Clone, Debug, Serialize, Deserialize)]
pub(crate) struct ReplayInvocation {
    pub module: String,
    pub runtime: String,
    pub service: String,
    pub operation: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub binding: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub target: Option<String>,
    pub mode: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub http_method: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub http_path: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub http_body: Option<Value>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub headers: BTreeMap<String, Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub principal: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tenant_id: Option<String>,
    pub contract_revision: String,
    pub generation: u64,
    pub trace_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub input: Option<Value>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub input_truncated: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub capabilities: Vec<RecordedCapability>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub capabilities_truncated: bool,
}

impl ReplayInvocation {
    pub(crate) fn capture(
        call: &Call,
        service: &Service,
        operation: &str,
        binding: Option<&str>,
        mode: &str,
        input: &Value,
    ) -> Self {
        let mut http_method = None;
        let mut http_path = None;
        let mut headers = BTreeMap::new();
        let is_top_level_ingress = call.stack.len() <= 1;
        let http_body = if is_top_level_ingress {
            call.raw_body
                .as_deref()
                .filter(|raw| raw.len() <= MAX_REPLAY_BYTES)
                .and_then(|raw| values::parse(raw.as_bytes()).ok())
        } else {
            None
        };
        if is_top_level_ingress
            && (!call.has_http_body || http_body.is_some())
            && let Some(req) = call.request.as_deref()
        {
            http_method = req["method"].as_str().map(str::to_owned);
            http_path = call
                .raw_uri
                .clone()
                .or_else(|| req["path"].as_str().map(str::to_owned));
            if let Some(raw_headers) = req["headers"].as_object() {
                for (name, values) in raw_headers {
                    if sensitive_header(name) {
                        continue;
                    }
                    if let Some(arr) = values.as_array() {
                        let items: Vec<String> = arr
                            .iter()
                            .filter_map(Value::as_str)
                            .map(str::to_owned)
                            .collect();
                        if !items.is_empty() {
                            headers.insert(name.clone(), items);
                        }
                    }
                }
            }
        }
        let encoded_input = values::encode(input);
        let (captured_input, input_truncated) = if encoded_input.len() <= MAX_REPLAY_BYTES {
            (Some(input.clone()), false)
        } else {
            (None, true)
        };
        let target = if binding.is_none() {
            call.schedule_target.clone().or_else(|| {
                (matches!(call.method.as_str(), "DURABLE" | "SCHEDULE") && !call.path.is_empty())
                    .then(|| call.path.clone())
            })
        } else {
            None
        };
        let (capabilities, capabilities_truncated) = call
            .transcript
            .lock()
            .expect("capability transcript mutex")
            .snapshot();
        Self {
            module: service.module.clone(),
            runtime: service.runtime.clone(),
            service: service.address.clone(),
            operation: operation.to_owned(),
            binding: binding.map(str::to_owned),
            target,
            mode: mode.to_owned(),
            http_method,
            http_path,
            http_body,
            headers,
            principal: call
                .principal_id()
                .filter(|id| !id.is_empty())
                .map(str::to_owned),
            tenant_id: call
                .principal
                .as_ref()
                .map(|p| p.tenant.as_str())
                .filter(|t| !t.is_empty())
                .map(str::to_owned),
            contract_revision: call.generation.identity.contract_revision.clone(),
            generation: call.generation.number,
            trace_id: call.trace_id.clone(),
            input: captured_input,
            input_truncated,
            capabilities,
            capabilities_truncated,
        }
    }
}

pub(crate) fn attach(
    result: Result<Outcome, Fault>,
    call: &Call,
    service: &Service,
    operation: &str,
    binding: Option<&str>,
    mode: &str,
    input: &Value,
) -> Result<Outcome, Fault> {
    result.map_err(|mut fault| {
        if fault.cause.is_some() && fault.replay.is_none() {
            fault.replay = Some(Box::new(ReplayInvocation::capture(
                call, service, operation, binding, mode, input,
            )));
        }
        fault
    })
}

fn sensitive_header(name: &str) -> bool {
    let lower = name.to_ascii_lowercase();
    matches!(
        lower.as_str(),
        "authorization" | "proxy-authorization" | "cookie" | "set-cookie" | "host"
    ) || lower.contains("secret")
        || lower.contains("token")
        || lower.contains("api-key")
        || lower.contains("apikey")
        || lower.starts_with("x-scenery-")
        || lower.starts_with("x-app-invocation-")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn scrubs_sensitive_headers_and_retains_safe_ones() {
        assert!(sensitive_header("Authorization"));
        assert!(sensitive_header("Cookie"));
        assert!(sensitive_header("X-API-Key"));
        assert!(sensitive_header("X-Webhook-Secret"));
        assert!(sensitive_header("X-Auth-Token"));
        assert!(!sensitive_header("content-type"));
        assert!(!sensitive_header("x-idempotency-id"));
    }

    #[test]
    fn capability_transcript_redacts_headers_and_enforces_bounds() {
        let mut transcript = CapabilityTranscript::default();
        let mut headers = BTreeMap::new();
        headers.insert("set-cookie".into(), vec!["sid=secret".into()]);
        headers.insert("content-type".into(), vec!["application/json".into()]);

        transcript.record_egress(
            "https://api.example.com/v1/quote?api_key=[redacted]".into(),
            "GET",
            Some("a".repeat(64)),
            Some(200),
            Some(&headers),
            Some("eyJvayI6dHJ1ZX0="),
            None,
            Duration::from_millis(42),
        );
        // Oversized response body is dropped and flagged truncated.
        let huge = "A".repeat(MAX_CAPABILITY_BODY_B64_BYTES + 100);
        transcript.record_egress(
            "https://api.example.com/v1/large".into(),
            "GET",
            Some("b".repeat(64)),
            Some(200),
            Some(&headers),
            Some(&huge),
            None,
            Duration::from_millis(12),
        );

        let (entries, truncated) = transcript.snapshot();
        assert!(!truncated);
        assert_eq!(entries.len(), 2);
        assert!(!entries[0].response_headers.contains_key("set-cookie"));
        assert_eq!(
            entries[0].response_headers.get("content-type"),
            Some(&vec!["application/json".into()])
        );
        assert_eq!(
            entries[0].response_body_base64.as_deref(),
            Some("eyJvayI6dHJ1ZX0=")
        );
        assert!(!entries[0].response_truncated);

        assert!(entries[1].response_body_base64.is_none());
        assert!(entries[1].response_truncated);

        // Exceeding entry cap marks transcript truncated.
        for idx in 0..MAX_TRANSCRIPT_ENTRIES + 5 {
            transcript.record_binding(&format!("mod/binding/op_{idx}"), false, None, Duration::from_millis(1));
        }
        let (entries, truncated) = transcript.snapshot();
        assert_eq!(entries.len(), MAX_TRANSCRIPT_ENTRIES);
        assert!(truncated);
    }
}
