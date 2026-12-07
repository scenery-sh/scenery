use std::cmp::Reverse;
use std::collections::BTreeMap;
use std::io::{Read, Write};
use std::sync::Arc;

use anyhow::{Result, bail, ensure};
use base64::Engine;
use base64::engine::general_purpose::STANDARD;
use bytes::Bytes;
use flate2::{Compression, bufread::GzDecoder, write::GzEncoder};
use http_body_util::BodyExt;
use hyper::body::Incoming;
use hyper::header::{HeaderName, HeaderValue};
use hyper::{HeaderMap, Request, StatusCode};
use percent_encoding::percent_decode_str;
use serde_json::{Map, Value, json};
use tokio::sync::{OwnedSemaphorePermit, Semaphore};

use crate::abi::Outcome;
use crate::auth::Claims;
use crate::host::{Call, Fault, Reply, body, empty, header};
use crate::plan::{Mapping, RequestPlan, ResponsePlan, Selection};
use crate::transport::GzipStream;
use crate::values;

const DEFAULT_BODY_BUDGET_BYTES: usize = 256 << 20;
const MIN_BODY_BUDGET_BYTES: usize = 1 << 20;
const MAX_STREAMED_REQUEST_BYTES: usize = 2 << 30;

/// Host-wide memory budget for concurrently buffered public HTTP request bodies.
/// Permits are tracked in 1 KiB units and released automatically when dropped.
#[derive(Clone)]
pub(crate) struct BodyBudget {
    permits: Arc<Semaphore>,
    capacity_kib: u32,
}

pub(crate) struct BodyPermit {
    budget: BodyBudget,
    permit: Option<OwnedSemaphorePermit>,
    reserved_kib: u32,
}

impl BodyPermit {
    /// Ensures at least `total_bytes` are reserved in the host-wide budget
    /// before allocating or extending a request buffer.
    pub(crate) fn try_grow_to(&mut self, total_bytes: usize) -> Result<(), Fault> {
        let need = total_bytes.div_ceil(1024);
        let need_u32 = u32::try_from(need).unwrap_or(u32::MAX);
        if need_u32 <= self.reserved_kib {
            return Ok(());
        }
        if need_u32 > self.budget.capacity_kib {
            return Err(overloaded());
        }
        let delta = need_u32 - self.reserved_kib;
        let extra = self
            .budget
            .permits
            .clone()
            .try_acquire_many_owned(delta)
            .map_err(|_| overloaded())?;
        match &mut self.permit {
            Some(existing) => existing.merge(extra),
            None => self.permit = Some(extra),
        }
        self.reserved_kib = need_u32;
        Ok(())
    }

    /// Releases excess reserved permits once an intermediate buffer (such as a
    /// compressed gzip body) has been dropped.
    pub(crate) fn shrink_to(&mut self, total_bytes: usize) {
        let need = total_bytes.div_ceil(1024);
        let need_u32 = u32::try_from(need).unwrap_or(u32::MAX);
        if need_u32 >= self.reserved_kib {
            return;
        }
        if need_u32 == 0 {
            self.permit = None;
            self.reserved_kib = 0;
            return;
        }
        let release = (self.reserved_kib - need_u32) as usize;
        if let Some(existing) = &mut self.permit
            && let Some(released) = existing.split(release)
        {
            drop(released);
            self.reserved_kib = need_u32;
        }
    }
}

impl BodyBudget {
    pub(crate) fn from_env() -> Self {
        let bytes = std::env::var("SCENERY_MAX_BUFFERED_BODY_BYTES")
            .ok()
            .and_then(|v| v.trim().parse::<usize>().ok())
            .map(|v| v.max(MIN_BODY_BUDGET_BYTES))
            .unwrap_or(DEFAULT_BODY_BUDGET_BYTES);
        Self::with_bytes(bytes)
    }

    pub(crate) fn with_bytes(bytes: usize) -> Self {
        let kib = bytes.div_ceil(1024).clamp(1, u32::MAX as usize) as u32;
        Self {
            permits: Arc::new(Semaphore::new(kib as usize)),
            capacity_kib: kib,
        }
    }

    pub(crate) fn try_acquire(&self, bytes: usize) -> Result<BodyPermit, Fault> {
        let mut permit = BodyPermit {
            budget: self.clone(),
            permit: None,
            reserved_kib: 0,
        };
        if bytes > 0 {
            permit.try_grow_to(bytes)?;
        }
        Ok(permit)
    }
}

fn overloaded() -> Fault {
    Fault::new(
        503,
        "transport.overloaded",
        "server request body memory budget is exhausted",
    )
}

pub(crate) struct StagingOptions<'a> {
    pub uploads: &'a crate::storage::StagedUploads,
    pub service: &'a crate::plan::Service,
    pub invocation_id: String,
    pub tenant_id: Option<String>,
    pub inline_threshold: usize,
}

pub(crate) struct DecodedRequest {
    pub input: Value,
    pub binary_stream: Option<(String, Vec<Bytes>, usize)>,
    pub staged_upload: Option<crate::storage::StagedUploadGuard>,
    pub _budget: Option<BodyPermit>,
}

#[cfg(test)]
pub(crate) async fn decode_request(
    request: Request<Incoming>,
    path: &BTreeMap<&str, &str>,
    plan: &RequestPlan,
    call: &mut Call,
) -> Result<Value, Fault> {
    let budget = BodyBudget::with_bytes(DEFAULT_BODY_BUDGET_BYTES);
    Ok(
        decode_request_with_budget(request, path, plan, call, &budget, true)
            .await?
            .input,
    )
}

#[cfg(test)]
pub(crate) async fn decode_request_with_budget(
    request: Request<Incoming>,
    path: &BTreeMap<&str, &str>,
    plan: &RequestPlan,
    call: &mut Call,
    budget: &BodyBudget,
    allow_streamed_bytes: bool,
) -> Result<DecodedRequest, Fault> {
    decode_request_with_staging(request, path, plan, call, budget, allow_streamed_bytes, None).await
}

pub(crate) async fn decode_request_with_staging(
    request: Request<Incoming>,
    path: &BTreeMap<&str, &str>,
    plan: &RequestPlan,
    call: &mut Call,
    budget: &BodyBudget,
    allow_streamed_bytes: bool,
    staging: Option<StagingOptions<'_>>,
) -> Result<DecodedRequest, Fault> {
    let mut mapped = Map::new();
    for mapping in &plan.mappings {
        let values = mapping_values(&request, path, mapping).map_err(|_| Fault::invalid())?;
        if values.is_empty() && mapping.optional {
            continue;
        }
        if mapped
            .insert(
                mapping.target.clone(),
                mapped_json(mapping, values).map_err(|_| Fault::invalid())?,
            )
            .is_some()
        {
            return Err(Fault::invalid());
        }
    }
    for mapping in &plan.context_mappings {
        let context = context_value(&mapping.source, call);
        if mapped.insert(mapping.target.clone(), context).is_some() {
            return Err(Fault::invalid());
        }
    }
    let mut binary_stream = None;
    let mut staged_upload = None;
    let mut body_permit = None;
    let decoded = if let Some(body) = &plan.body {
        call.has_http_body = true;
        let (payload, streamed_raw, staged_guard, permit) =
            decode_body_with_staging(request, body, budget, allow_streamed_bytes, staging).await?;
        body_permit = permit;
        staged_upload = staged_guard;
        if let Some((chunks, len)) = streamed_raw {
            binary_stream = Some((body.target.clone(), chunks, len));
        }
        if matches!(body.codec.as_str(), "json" | "problem_json") {
            let encoded_payload = values::encode(&payload);
            if encoded_payload.len() <= 256 << 10 {
                call.raw_body = Some(encoded_payload);
            }
        }
        let result = if !body.target.is_empty() {
            if mapped.insert(body.target.clone(), payload).is_some() {
                return Err(Fault::invalid());
            }
            Value::Object(mapped)
        } else if mapped.is_empty() && body.include.is_empty() && body.except.is_empty() {
            payload
        } else {
            let Value::Object(fields) = payload else {
                return Err(Fault::invalid());
            };
            for (name, value) in fields {
                if (!body.include.is_empty() && !body.include.contains(&name))
                    || body.except.contains(&name)
                    || mapped.insert(name, value).is_some()
                {
                    return Err(Fault::invalid());
                }
            }
            Value::Object(mapped)
        };
        let encoded_len = values::encode(&result).len();
        let wire_len = serde_json::to_vec(&result)
            .map_err(Fault::internal)?
            .len();
        if encoded_len > MAX_ENVELOPE_BODY_BYTES || wire_len > MAX_ENVELOPE_BODY_BYTES {
            return Err(payload_too_large());
        }
        result
    } else {
        crate::http_timeout::request_body_finished(request.extensions());
        Value::Object(mapped)
    };
    Ok(DecodedRequest {
        input: decoded,
        binary_stream,
        staged_upload,
        _budget: body_permit,
    })
}

fn context_value(source: &str, call: &Call) -> Value {
    match source {
        "principal.id" | "principal.uid" => {
            json!(call.principal.as_ref().map_or("", |p| p.user.as_str()))
        }
        "principal.data" => call.principal.as_ref().map_or(Value::Null, Claims::data),
        "context.method" => json!(call.method),
        "context.path" => json!(call.path),
        "context.invocation_id" => json!(call.invocation_id),
        "context.trace_id" => json!(call.trace_id),
        "context.caller_binding" => json!(call.caller),
        "context.deadline" => json!(call.wire_deadline()),
        "context.execution_id" => json!(call.execution_id.as_deref().unwrap_or_default()),
        "context.locale" | "context.deployment" => json!(""),
        _ => {
            let path = source.strip_prefix("principal.").unwrap_or(source);
            let path = path.strip_prefix("data.").unwrap_or(path);
            let mut result = call.principal.as_ref().map_or(Value::Null, Claims::data);
            for item in path.split('.') {
                let pascal: String = item
                    .split('_')
                    .map(|part| {
                        let mut characters = part.chars();
                        characters
                            .next()
                            .map(|first| first.to_uppercase().to_string() + characters.as_str())
                            .unwrap_or_default()
                    })
                    .collect();
                let pascal = pascal.replace("Id", "ID");
                result = result.get(&pascal).cloned().unwrap_or(Value::Null);
            }
            result
        }
    }
}

/// Reports whether a decoded path segment stays one ordinary segment.
fn safe_segment(value: &str) -> bool {
    !matches!(value, "." | "..") && !value.contains(['/', '\\', '\0'])
}

pub(crate) fn decode_piece(value: &str) -> Result<String> {
    for (index, byte) in value.bytes().enumerate() {
        if byte == b'%' {
            ensure!(
                value
                    .as_bytes()
                    .get(index + 1..index + 3)
                    .is_some_and(|digits| digits.iter().all(u8::is_ascii_hexdigit)),
                "invalid escape"
            );
        }
    }
    Ok(percent_decode_str(value).decode_utf8()?.into_owned())
}

/// Decodes a path parameter into one safe segment, or a path tail into the
/// remainder of the path, whose every segment is decoded once and is safe.
fn path_values(path: &BTreeMap<&str, &str>, mapping: &Mapping) -> Result<Vec<String>> {
    let Some(value) = path.get(mapping.name.as_str()) else {
        return Ok(vec![]);
    };
    if mapping.source == "path" {
        let value = decode_piece(value)?;
        ensure!(safe_segment(&value), "invalid path segment");
        return Ok(vec![value]);
    }
    if value.is_empty() {
        // The compiler pins what an empty tail means to its type.
        return match mapping.ty.trim() {
            "string" => Ok(vec![String::new()]),
            "optional(relative_path)" => Ok(vec![]),
            _ => bail!("empty path tail"),
        };
    }
    let mut segments = Vec::new();
    for segment in value.split('/') {
        ensure!(
            !segment.is_empty() && !segment.contains('\\'),
            "invalid path-tail segment"
        );
        let decoded = decode_piece(segment)?;
        // A segment that decodes twice into a separator or a dot segment
        // would escape a handler that decodes again.
        ensure!(
            safe_segment(&decoded)
                && decode_piece(&decoded).map_or(true, |twice| safe_segment(&twice)),
            "invalid path-tail segment"
        );
        segments.push(decoded);
    }
    Ok(vec![segments.join("/")])
}

fn mapping_values(
    request: &Request<Incoming>,
    path: &BTreeMap<&str, &str>,
    mapping: &Mapping,
) -> Result<Vec<String>> {
    match mapping.source.as_str() {
        "path" | "path_tail" => path_values(path, mapping),
        "query" => {
            let mut values = Vec::new();
            for pair in request
                .uri()
                .query()
                .unwrap_or_default()
                .split('&')
                .filter(|pair| !pair.is_empty())
            {
                let (name, raw) = pair.split_once('=').unwrap_or((pair, ""));
                if decode_piece(name)? == mapping.name {
                    if mapping.encoding == "comma" {
                        for value in raw.split(',') {
                            values.push(decode_piece(value)?);
                        }
                    } else {
                        values.push(decode_piece(raw)?);
                    }
                }
            }
            Ok(values)
        }
        "header" => {
            let mut values = Vec::new();
            for value in request.headers().get_all(mapping.name.as_str()) {
                let value = value.to_str()?;
                if mapping.encoding == "comma" {
                    values.extend(value.split(',').map(|v| v.trim_matches([' ', '\t']).into()));
                } else {
                    values.push(value.trim_matches([' ', '\t']).into());
                }
            }
            Ok(values)
        }
        "cookie" => request
            .headers()
            .get_all("cookie")
            .iter()
            .map(|value| value.to_str().map_err(anyhow::Error::from))
            .collect::<Result<Vec<_>>>()?
            .into_iter()
            .flat_map(|header| header.split(';'))
            .filter_map(|part| part.trim().split_once('='))
            .filter(|(key, _)| *key == mapping.name)
            .map(|(_, value)| decode_piece(value))
            .collect(),
        _ => bail!("unsupported mapping"),
    }
}

fn mapped_json(mapping: &Mapping, values: Vec<String>) -> Result<Value> {
    if mapping.encoding == "json" {
        ensure!(values.len() == 1, "invalid JSON mapping");
        return crate::values::parse(values[0].as_bytes());
    }
    let mut ty = mapping.ty.trim();
    while let Some(inner) = ty
        .strip_prefix("optional(")
        .or_else(|| ty.strip_prefix("nullable("))
        .and_then(|t| t.strip_suffix(')'))
    {
        ty = inner.trim();
    }
    let scalar = |ty, text: String| -> Result<Value> {
        ensure!(
            mapping.enum_values.is_empty() || mapping.enum_values.contains(&text),
            "unknown enum value"
        );
        scalar_text(ty, text)
    };
    if let Some(inner) = ty
        .strip_prefix("list(")
        .or_else(|| ty.strip_prefix("set("))
        .and_then(|t| t.strip_suffix(')'))
    {
        Ok(Value::Array(
            values
                .into_iter()
                .map(|value| scalar(inner.trim(), value))
                .collect::<Result<_>>()?,
        ))
    } else {
        ensure!(values.len() == 1, "scalar mapping requires one value");
        scalar(ty, values.into_iter().next().expect("one value"))
    }
}

fn scalar_text(ty: &str, text: String) -> Result<Value> {
    match ty {
        "bool" => match text.as_str() {
            "true" => Ok(Value::Bool(true)),
            "false" => Ok(Value::Bool(false)),
            _ => bail!("invalid boolean"),
        },
        "int32" => {
            let value: i32 = text.parse()?;
            ensure!(value.to_string() == text, "noncanonical integer");
            Ok(json!(value))
        }
        "uint32" => {
            let value: u32 = text.parse()?;
            ensure!(value.to_string() == text, "noncanonical integer");
            Ok(json!(value))
        }
        "float32" | "float64" => {
            let value: serde_json::Number = text.parse()?;
            ensure!(value.as_f64().is_some_and(f64::is_finite), "invalid float");
            Ok(Value::Number(value))
        }
        _ => Ok(Value::String(text)),
    }
}

fn unsupported_media() -> Fault {
    Fault::new(
        415,
        "transport.unsupported_media_type",
        "unsupported request content type",
    )
}

fn payload_too_large() -> Fault {
    Fault::new(
        413,
        "transport.payload_too_large",
        "request body exceeds the maximum allowed size",
    )
}

pub(crate) const MAX_ENVELOPE_BODY_BYTES: usize = scenery_wire::MAX_METADATA - (256 << 10);
pub(crate) const MAX_ENVELOPE_RAW_BYTES: usize = (MAX_ENVELOPE_BODY_BYTES / 4) * 3;

/// Reads the declared media type of a request body. A body without one, or
/// in a charset other than UTF-8, is never decoded.
pub(crate) fn media_type(headers: &HeaderMap) -> Result<mime_guess::mime::Mime, Fault> {
    let mime = headers
        .get("content-type")
        .and_then(|v| v.to_str().ok())
        .map(str::parse::<mime_guess::mime::Mime>)
        .transpose()
        .map_err(|_| Fault::invalid())?
        .ok_or_else(unsupported_media)?;
    if mime
        .get_param("charset")
        .is_some_and(|value| !value.as_str().eq_ignore_ascii_case("utf-8"))
    {
        return Err(Fault::invalid());
    }
    Ok(mime)
}

/// Requires a JSON request body. Browsers can send other simple media types
/// cross-site without a preflight, so this is also the CSRF barrier of the
/// framework's own JSON routes.
pub(crate) fn require_json(headers: &HeaderMap) -> Result<(), Fault> {
    if media_type(headers)?.essence_str() == "application/json" {
        Ok(())
    } else {
        Err(unsupported_media())
    }
}

#[cfg(test)]
async fn decode_body(
    request: Request<Incoming>,
    plan: &crate::plan::BodyPlan,
) -> Result<Value, Fault> {
    let budget = BodyBudget::with_bytes(DEFAULT_BODY_BUDGET_BYTES);
    Ok(decode_body_with_budget(request, plan, &budget, true).await?.0)
}

struct ChunkedBody {
    chunks: Vec<Bytes>,
    len: usize,
}

impl ChunkedBody {
    /// Flattens chunks into a single `Bytes` buffer, accounting for the
    /// temporary second allocation in `permit` before allocating when >1 chunk.
    fn into_contiguous(mut self, permit: &mut BodyPermit) -> Result<Bytes, Fault> {
        if self.chunks.is_empty() {
            return Ok(Bytes::new());
        }
        if self.chunks.len() == 1 {
            return Ok(self.chunks.pop().expect("single chunk"));
        }
        let doubled = self.len.checked_mul(2).ok_or_else(overloaded)?;
        permit.try_grow_to(doubled)?;
        let mut flat = Vec::with_capacity(self.len);
        for chunk in self.chunks {
            flat.extend_from_slice(&chunk);
        }
        permit.shrink_to(self.len);
        Ok(Bytes::from(flat))
    }
}

async fn read_request_budgeted(
    request: Request<Incoming>,
    read_limit: usize,
    permit: &mut BodyPermit,
) -> Result<ChunkedBody, Fault> {
    const COALESCE_BLOCK: usize = 64 << 10;
    const CHUNK_META_OVERHEAD: usize = 64;
    let (parts, mut body) = request.into_parts();
    let mut chunks = Vec::new();
    let mut staging: Vec<u8> = Vec::new();
    let mut total_len = 0usize;
    while let Some(frame) = body.frame().await {
        let frame = frame.map_err(|_| Fault::invalid())?;
        if let Ok(chunk) = frame.into_data() {
            if chunk.is_empty() {
                continue;
            }
            let next_len = total_len
                .checked_add(chunk.len())
                .ok_or_else(payload_too_large)?;
            if next_len > read_limit {
                return Err(payload_too_large());
            }
            // Account for payload bytes plus per-chunk descriptor overhead and
            // bounded staging capacity BEFORE retaining the chunk.
            let overhead = chunks
                .len()
                .saturating_add(2)
                .saturating_mul(CHUNK_META_OVERHEAD);
            let accounted = next_len
                .checked_add(overhead)
                .ok_or_else(overloaded)?;
            permit.try_grow_to(accounted)?;
            total_len = next_len;
            if chunk.len() >= COALESCE_BLOCK / 2 {
                if !staging.is_empty() {
                    chunks.push(Bytes::from(std::mem::take(&mut staging)));
                }
                chunks.push(chunk);
            } else {
                if staging.is_empty() {
                    staging.reserve_exact(COALESCE_BLOCK.min(read_limit - (total_len - chunk.len())));
                }
                if staging.len() + chunk.len() > COALESCE_BLOCK {
                    chunks.push(Bytes::from(std::mem::take(&mut staging)));
                    staging.reserve_exact(COALESCE_BLOCK.min(read_limit - (total_len - chunk.len())));
                }
                staging.extend_from_slice(&chunk);
                if staging.len() >= COALESCE_BLOCK {
                    chunks.push(Bytes::from(std::mem::take(&mut staging)));
                }
            }
        }
    }
    if !staging.is_empty() {
        chunks.push(Bytes::from(staging));
    }
    // Lift the upload read deadline once the body is fully received so handler
    // execution is bounded by the total invocation timeout, not read_timeout.
    crate::http_timeout::request_body_finished(&parts.extensions);
    Ok(ChunkedBody {
        chunks,
        len: total_len,
    })
}

#[cfg(test)]
async fn decode_body_with_budget(
    request: Request<Incoming>,
    plan: &crate::plan::BodyPlan,
    budget: &BodyBudget,
    allow_streamed_bytes: bool,
) -> Result<(Value, Option<(Vec<Bytes>, usize)>, Option<BodyPermit>), Fault> {
    let (value, streamed, _staged, permit) =
        decode_body_with_staging(request, plan, budget, allow_streamed_bytes, None).await?;
    Ok((value, streamed, permit))
}

/// Extracts an optional sanitized upload basename from `Content-Disposition`.
pub(crate) fn extract_upload_filename(headers: &HeaderMap) -> Option<String> {
    let raw = headers.get("content-disposition")?.to_str().ok()?;
    let mut candidate: Option<String> = None;
    for part in raw.split(';').skip(1) {
        let Some((key, value)) = part.trim().split_once('=') else {
            continue;
        };
        let key = key.trim();
        let value = value.trim();
        if key.eq_ignore_ascii_case("filename*") {
            // RFC 5987: charset'lang'percent-encoded
            if let Some((_, encoded)) = value.rsplit_once('\'')
                && let Ok(decoded) = decode_piece(encoded)
            {
                candidate = Some(decoded);
                break;
            }
        } else if key.eq_ignore_ascii_case("filename") && candidate.is_none() {
            let trimmed = value
                .strip_prefix('"')
                .and_then(|v| v.strip_suffix('"'))
                .unwrap_or(value);
            candidate = Some(trimmed.to_owned());
        }
    }
    let name = candidate?;
    let base = name.rsplit(['/', '\\']).next().unwrap_or_default().trim();
    if base.is_empty()
        || matches!(base, "." | "..")
        || base.len() > 255
        || base.chars().any(char::is_control)
    {
        return None;
    }
    Some(base.to_owned())
}

struct BoundedDecompressSink {
    buf: Vec<u8>,
    total: usize,
    limit: usize,
    exceeded: bool,
}

impl Write for BoundedDecompressSink {
    fn write(&mut self, data: &[u8]) -> std::io::Result<usize> {
        let Some(next) = self.total.checked_add(data.len()) else {
            self.exceeded = true;
            return Err(std::io::Error::other("decompressed limit exceeded"));
        };
        if next > self.limit {
            self.exceeded = true;
            return Err(std::io::Error::other("decompressed limit exceeded"));
        }
        self.total = next;
        self.buf.extend_from_slice(data);
        Ok(data.len())
    }

    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

/// Streams an incoming HTTP request body directly into Host staging storage
/// without buffering the full body in RAM, incrementally computing `size` and
/// `sha256` and enforcing both compressed and decompressed byte ceilings.
async fn stream_request_to_staging(
    request: Request<Incoming>,
    encoding: &str,
    read_limit: usize,
    decompressed_limit: usize,
    content_type: String,
    staging: &StagingOptions<'_>,
) -> Result<crate::storage::StagedUploadGuard, Fault> {
    let filename = extract_upload_filename(request.headers());
    let (parts, mut body) = request.into_parts();
    let mut writer = crate::storage::StagingWriter::open(
        staging.service,
        content_type,
        filename,
        staging.tenant_id.clone(),
    )
    .await?;
    let mut wire_len = 0usize;
    let stream_result: Result<(), Fault> = if encoding == "identity" {
        async {
            while let Some(frame) = body.frame().await {
                let frame = frame.map_err(|_| Fault::invalid())?;
                if let Ok(chunk) = frame.into_data() {
                    if chunk.is_empty() {
                        continue;
                    }
                    let next_len = wire_len
                        .checked_add(chunk.len())
                        .ok_or_else(payload_too_large)?;
                    if next_len > read_limit {
                        return Err(payload_too_large());
                    }
                    wire_len = next_len;
                    writer.write_chunk(&chunk).await?;
                }
            }
            Ok(())
        }
        .await
    } else if encoding == "gzip" {
        async {
            let sink = BoundedDecompressSink {
                buf: Vec::new(),
                total: 0,
                limit: decompressed_limit,
                exceeded: false,
            };
            let mut decoder = flate2::write::GzDecoder::new(sink);
            const SLICE_BYTES: usize = 4 << 10;
            while let Some(frame) = body.frame().await {
                let frame = frame.map_err(|_| Fault::invalid())?;
                if let Ok(chunk) = frame.into_data() {
                    if chunk.is_empty() {
                        continue;
                    }
                    let next_len = wire_len
                        .checked_add(chunk.len())
                        .ok_or_else(payload_too_large)?;
                    if next_len > read_limit {
                        return Err(payload_too_large());
                    }
                    wire_len = next_len;
                    let mut slice = chunk.as_ref();
                    while !slice.is_empty() {
                        let step = slice.len().min(SLICE_BYTES);
                        let part = &slice[..step];
                        match decoder.write(part) {
                            Ok(0) => return Err(Fault::invalid()),
                            Ok(n) => {
                                slice = &slice[n..];
                            }
                            Err(_) => {
                                return Err(if decoder.get_ref().exceeded {
                                    payload_too_large()
                                } else {
                                    Fault::invalid()
                                });
                            }
                        }
                        if !decoder.get_ref().buf.is_empty() {
                            let drained = std::mem::take(&mut decoder.get_mut().buf);
                            writer.write_chunk(&drained).await?;
                        }
                    }
                }
            }
            if decoder.try_finish().is_err() {
                return Err(if decoder.get_ref().exceeded {
                    payload_too_large()
                } else {
                    Fault::invalid()
                });
            }
            let sink = decoder.finish().map_err(|_| Fault::invalid())?;
            if !sink.buf.is_empty() {
                writer.write_chunk(&sink.buf).await?;
            }
            Ok(())
        }
        .await
    } else {
        Err(Fault::invalid())
    };
    if let Err(fault) = stream_result {
        writer.abort().await;
        return Err(fault);
    }
    crate::http_timeout::request_body_finished(&parts.extensions);
    let (meta, backend) = writer.finish().await?;
    Ok(staging.uploads.register(
        staging.invocation_id.to_owned(),
        staging.service.address.clone(),
        meta,
        backend,
    ))
}

/// Reads an incoming identity `bytes` body with `BodyPermit`, automatically
/// spilling into Host staging storage if a chunked upload exceeds
/// `inline_threshold` so RAM stays bounded by `inline_threshold`.
#[allow(clippy::too_many_arguments)]
async fn read_or_spill_to_staging(
    request: Request<Incoming>,
    read_limit: usize,
    content_type: String,
    permit: &mut BodyPermit,
    staging: &StagingOptions<'_>,
) -> Result<Result<ChunkedBody, crate::storage::StagedUploadGuard>, Fault> {
    const COALESCE_BLOCK: usize = 64 << 10;
    const CHUNK_META_OVERHEAD: usize = 64;
    let filename = extract_upload_filename(request.headers());
    let (parts, mut body) = request.into_parts();
    let mut chunks: Vec<Bytes> = Vec::new();
    let mut coalesce: Vec<u8> = Vec::new();
    let mut total_len = 0usize;
    let mut writer: Option<crate::storage::StagingWriter> = None;

    while let Some(frame) = body.frame().await {
        let frame = match frame {
            Ok(frame) => frame,
            Err(_) => {
                if let Some(w) = writer.take() {
                    w.abort().await;
                }
                return Err(Fault::invalid());
            }
        };
        if let Ok(chunk) = frame.into_data() {
            if chunk.is_empty() {
                continue;
            }
            let next_len = match total_len.checked_add(chunk.len()) {
                Some(n) if n <= read_limit => n,
                _ => {
                    if let Some(w) = writer.take() {
                        w.abort().await;
                    }
                    return Err(payload_too_large());
                }
            };
            if let Some(w) = writer.as_mut() {
                total_len = next_len;
                if let Err(err) = w.write_chunk(&chunk).await {
                    if let Some(w) = writer.take() {
                        w.abort().await;
                    }
                    return Err(err);
                }
                continue;
            }
            if next_len > staging.inline_threshold {
                let mut w = crate::storage::StagingWriter::open(
                    staging.service,
                    content_type.clone(),
                    filename.clone(),
                    staging.tenant_id.clone(),
                )
                .await?;
                for prev in std::mem::take(&mut chunks) {
                    if let Err(err) = w.write_chunk(&prev).await {
                        w.abort().await;
                        return Err(err);
                    }
                }
                if !coalesce.is_empty() {
                    let prev = std::mem::take(&mut coalesce);
                    if let Err(err) = w.write_chunk(&prev).await {
                        w.abort().await;
                        return Err(err);
                    }
                }
                permit.shrink_to(0);
                if let Err(err) = w.write_chunk(&chunk).await {
                    w.abort().await;
                    return Err(err);
                }
                total_len = next_len;
                writer = Some(w);
                continue;
            }
            let overhead = chunks
                .len()
                .saturating_add(2)
                .saturating_mul(CHUNK_META_OVERHEAD);
            let accounted = next_len
                .checked_add(overhead)
                .ok_or_else(overloaded)?;
            permit.try_grow_to(accounted)?;
            total_len = next_len;
            if chunk.len() >= COALESCE_BLOCK / 2 {
                if !coalesce.is_empty() {
                    chunks.push(Bytes::from(std::mem::take(&mut coalesce)));
                }
                chunks.push(chunk);
            } else {
                if coalesce.is_empty() {
                    coalesce.reserve_exact(
                        COALESCE_BLOCK.min(read_limit - (total_len - chunk.len())),
                    );
                }
                if coalesce.len() + chunk.len() > COALESCE_BLOCK {
                    chunks.push(Bytes::from(std::mem::take(&mut coalesce)));
                    coalesce.reserve_exact(
                        COALESCE_BLOCK.min(read_limit - (total_len - chunk.len())),
                    );
                }
                coalesce.extend_from_slice(&chunk);
                if coalesce.len() >= COALESCE_BLOCK {
                    chunks.push(Bytes::from(std::mem::take(&mut coalesce)));
                }
            }
        }
    }
    crate::http_timeout::request_body_finished(&parts.extensions);
    if let Some(w) = writer {
        let (meta, backend) = w.finish().await?;
        let guard = staging.uploads.register(
            staging.invocation_id.to_owned(),
            staging.service.address.clone(),
            meta,
            backend,
        );
        return Ok(Err(guard));
    }
    if !coalesce.is_empty() {
        chunks.push(Bytes::from(coalesce));
    }
    Ok(Ok(ChunkedBody {
        chunks,
        len: total_len,
    }))
}

#[allow(clippy::type_complexity)]
async fn decode_body_with_staging(
    request: Request<Incoming>,
    plan: &crate::plan::BodyPlan,
    budget: &BodyBudget,
    allow_streamed_bytes: bool,
    staging: Option<StagingOptions<'_>>,
) -> Result<
    (
        Value,
        Option<(Vec<Bytes>, usize)>,
        Option<crate::storage::StagedUploadGuard>,
        Option<BodyPermit>,
    ),
    Fault,
> {
    let mime = media_type(request.headers())?;
    let default = match plan.codec.as_str() {
        "json" => "application/json",
        "problem_json" => "application/problem+json",
        "text" => "text/plain",
        "bytes" => "application/octet-stream",
        "form" => "application/x-www-form-urlencoded",
        "multipart" => "multipart/form-data",
        _ => return Err(Fault::internal("unsupported HTTP body codec")),
    };
    if !(if plan.accepted_media_types.is_empty() {
        request_media_matches(&mime, default)
    } else {
        plan.accepted_media_types
            .iter()
            .any(|value| request_media_matches(&mime, value))
    }) {
        return Err(unsupported_media());
    }
    let mut encodings = Vec::new();
    for value in request.headers().get_all("content-encoding") {
        let text = value.to_str().map_err(|_| Fault::invalid())?;
        for part in text
            .split(',')
            .map(str::trim)
            .filter(|part| !part.is_empty())
        {
            encodings.push(part.to_ascii_lowercase());
        }
    }
    let encoding = match encodings.as_slice() {
        [] => "identity",
        [single] => single.as_str(),
        _ => return Err(Fault::invalid()),
    };
    if encoding != "identity"
        && !plan
            .supported_content_encoding
            .iter()
            .any(|item| item.trim().eq_ignore_ascii_case(encoding))
    {
        return Err(Fault::invalid());
    }
    let limit = |value, default| if value > 0 { value } else { default };
    let is_streamable_bytes = plan.codec == "bytes" && allow_streamed_bytes;
    let envelope_cap = if is_streamable_bytes {
        MAX_STREAMED_REQUEST_BYTES
    } else if plan.codec == "bytes"
        || (plan.codec == "multipart"
            && plan
                .multipart_parts
                .iter()
                .any(|part| matches!(part.kind.as_str(), "file" | "bytes")))
    {
        MAX_ENVELOPE_RAW_BYTES
    } else {
        MAX_ENVELOPE_BODY_BYTES
    };
    let compressed = limit(plan.max_compressed_bytes, 8 << 20);
    let decompressed = limit(plan.max_decompressed_bytes, 16 << 20).min(envelope_cap);
    let read_limit = if encoding == "identity" {
        compressed.min(decompressed)
    } else if is_streamable_bytes {
        compressed.min(MAX_STREAMED_REQUEST_BYTES)
    } else {
        compressed.min(MAX_ENVELOPE_BODY_BYTES)
    };
    let declared_len = request
        .headers()
        .get(hyper::header::CONTENT_LENGTH)
        .and_then(|value| value.to_str().ok())
        .and_then(|value| value.trim().parse::<u64>().ok());
    if let Some(content_length) = declared_len
        && content_length > read_limit as u64
    {
        return Err(payload_too_large());
    }
    let upload_filename = extract_upload_filename(request.headers());
    // Stream directly to Host staging storage (zero RAM buffering) when the
    // route explicitly requests staging (`inline_threshold == 0`) or when a
    // declared Content-Length exceeds the inline threshold.
    if is_streamable_bytes
        && let Some(ref staging_opts) = staging
    {
        let stage_immediately = staging_opts.inline_threshold == 0
            || declared_len.is_some_and(|len| len > staging_opts.inline_threshold as u64);
        if stage_immediately {
            let guard = stream_request_to_staging(
                request,
                encoding,
                read_limit,
                decompressed,
                mime.essence_str().to_owned(),
                staging_opts,
            )
            .await?;
            return Ok((json!(""), None, Some(guard), None));
        }
    }
    let initial_reserve = declared_len
        .and_then(|len| usize::try_from(len).ok())
        .unwrap_or(0);
    let mut permit = budget.try_acquire(initial_reserve)?;
    let mut payload = if is_streamable_bytes
        && encoding == "identity"
        && let Some(ref staging_opts) = staging
    {
        match read_or_spill_to_staging(
            request,
            read_limit,
            mime.essence_str().to_owned(),
            &mut permit,
            staging_opts,
        )
        .await?
        {
            Ok(chunked) => chunked,
            Err(guard) => return Ok((json!(""), None, Some(guard), None)),
        }
    } else {
        read_request_budgeted(request, read_limit, &mut permit).await?
    };
    if encoding == "gzip" {
        let compressed_bytes = payload.into_contiguous(&mut permit)?;
        let compressed_len = compressed_bytes.len();
        let mut reader = compressed_bytes.as_ref();
        let mut decoder = GzDecoder::new(&mut reader);
        let mut out_chunks: Vec<Bytes> = Vec::new();
        let mut out_len = 0usize;
        let mut chunk = [0u8; 64 << 10];
        let mut spilled_writer: Option<crate::storage::StagingWriter> = None;
        loop {
            let n = decoder.read(&mut chunk).map_err(|_| Fault::invalid())?;
            if n == 0 {
                break;
            }
            let next_out = out_len
                .checked_add(n)
                .ok_or_else(payload_too_large)?;
            if next_out > decompressed {
                if let Some(w) = spilled_writer.take() {
                    w.abort().await;
                }
                return Err(payload_too_large());
            }
            if let Some(w) = spilled_writer.as_mut() {
                if let Err(err) = w.write_chunk(&chunk[..n]).await {
                    if let Some(w) = spilled_writer.take() {
                        w.abort().await;
                    }
                    return Err(err);
                }
                out_len = next_out;
                continue;
            }
            if is_streamable_bytes
                && let Some(ref staging_opts) = staging
                && next_out > staging_opts.inline_threshold
            {
                let mut w = crate::storage::StagingWriter::open(
                    staging_opts.service,
                    mime.essence_str().to_owned(),
                    upload_filename.clone(),
                    staging_opts.tenant_id.clone(),
                )
                .await?;
                for prev in std::mem::take(&mut out_chunks) {
                    if let Err(err) = w.write_chunk(&prev).await {
                        w.abort().await;
                        return Err(err);
                    }
                }
                permit.shrink_to(compressed_len);
                if let Err(err) = w.write_chunk(&chunk[..n]).await {
                    w.abort().await;
                    return Err(err);
                }
                spilled_writer = Some(w);
                out_len = next_out;
                continue;
            }
            // Account for both compressed input and exact chunked decompressed
            // output before allocating each chunk.
            let combined = compressed_len
                .checked_add(next_out)
                .ok_or_else(overloaded)?;
            permit.try_grow_to(combined)?;
            out_chunks.push(Bytes::copy_from_slice(&chunk[..n]));
            out_len = next_out;
        }
        if !reader.is_empty() {
            if let Some(w) = spilled_writer.take() {
                w.abort().await;
            }
            return Err(Fault::invalid());
        }
        drop(compressed_bytes);
        if let Some(w) = spilled_writer {
            drop(permit);
            let staging_opts = staging.as_ref().expect("staging enabled when spilled");
            let (meta, backend) = w.finish().await?;
            let guard = staging_opts.uploads.register(
                staging_opts.invocation_id.to_owned(),
                staging_opts.service.address.clone(),
                meta,
                backend,
            );
            return Ok((json!(""), None, Some(guard), None));
        }
        permit.shrink_to(out_len);
        payload = ChunkedBody {
            chunks: out_chunks,
            len: out_len,
        };
    } else if encoding != "identity" {
        return Err(Fault::invalid());
    }
    if payload.len > decompressed {
        return Err(payload_too_large());
    }
    if plan.codec == "bytes" && is_streamable_bytes && payload.len > MAX_ENVELOPE_RAW_BYTES {
        if let Some(ref staging_opts) = staging {
            let mut writer = crate::storage::StagingWriter::open(
                staging_opts.service,
                mime.essence_str().to_owned(),
                upload_filename,
                staging_opts.tenant_id.clone(),
            )
            .await?;
            for c in payload.chunks {
                if let Err(err) = writer.write_chunk(&c).await {
                    writer.abort().await;
                    return Err(err);
                }
            }
            drop(permit);
            let (meta, backend) = writer.finish().await?;
            let guard = staging_opts.uploads.register(
                staging_opts.invocation_id.to_owned(),
                staging_opts.service.address.clone(),
                meta,
                backend,
            );
            return Ok((json!(""), None, Some(guard), None));
        }
        return Ok((
            json!(""),
            Some((payload.chunks, payload.len)),
            None,
            Some(permit),
        ));
    }
    let payload = payload.into_contiguous(&mut permit)?;
    match plan.codec.as_str() {
        "json" | "problem_json" => Ok((
            values::parse(&payload).map_err(|_| Fault::invalid())?,
            None,
            None,
            Some(permit),
        )),
        "text" => Ok((
            String::from_utf8(payload.to_vec())
                .map(Value::String)
                .map_err(|_| Fault::invalid())?,
            None,
            None,
            Some(permit),
        )),
        "bytes" => Ok((json!(STANDARD.encode(payload)), None, None, Some(permit))),
        "form" => {
            let text = std::str::from_utf8(&payload).map_err(|_| Fault::invalid())?;
            let mut form = values::query_pairs(Some(text));
            let mut result = Map::new();
            for field in &plan.fields {
                match form.remove(&field.name) {
                    Some(values) => {
                        result.insert(
                            field.target.clone(),
                            mapped_json(field, values).map_err(|_| Fault::invalid())?,
                        );
                    }
                    None if field.optional => {}
                    None => return Err(Fault::invalid()),
                }
            }
            if !form.is_empty() {
                return Err(Fault::invalid());
            }
            Ok((Value::Object(result), None, None, Some(permit)))
        }
        "multipart" => {
            let boundary = mime
                .get_param("boundary")
                .map(|value| value.as_str())
                .ok_or_else(Fault::invalid)?;
            Ok((
                multipart(payload, boundary, plan).await?,
                None,
                None,
                Some(permit),
            ))
        }
        _ => Err(Fault::new(
            415,
            "transport.unsupported_media_type",
            "unsupported request body",
        )),
    }
}

async fn multipart(
    payload: Bytes,
    boundary: &str,
    plan: &crate::plan::BodyPlan,
) -> Result<Value, Fault> {
    let input = futures_util::stream::once(async move { Ok::<_, std::io::Error>(payload) });
    let mut multipart = multer::Multipart::new(input, boundary);
    let mut result: BTreeMap<&str, Vec<Value>> = BTreeMap::new();
    let limit = if plan.max_multipart_parts == 0 {
        128
    } else {
        plan.max_multipart_parts
    };
    let mut seen = 0;
    while let Some(mut field) = multipart.next_field().await.map_err(|_| Fault::invalid())? {
        seen += 1;
        if seen > limit {
            return Err(Fault::invalid());
        }
        let name = field.name().ok_or_else(Fault::invalid)?;
        let spec = plan
            .multipart_parts
            .iter()
            .find(|part| part.name == name)
            .ok_or_else(Fault::invalid)?;
        let data = result.entry(spec.name.as_str()).or_default();
        if !spec.multiple && !data.is_empty() {
            return Err(Fault::invalid());
        }
        let filename = field
            .file_name()
            .map(|filename| filename.rsplit('/').next().unwrap_or_default().to_owned());
        if (spec.kind == "file") != filename.as_ref().is_some_and(|file| !file.is_empty()) {
            return Err(Fault::invalid());
        }
        let media = field
            .content_type()
            .map_or("text/plain", |ty| ty.essence_str())
            .to_owned();
        if !spec.media_types.is_empty()
            && !spec
                .media_types
                .iter()
                .any(|allowed| media_matches(allowed, &media))
        {
            return Err(Fault::invalid());
        }
        let mut bytes = Vec::new();
        let max_bytes = if spec.max_bytes == 0 {
            8 << 20
        } else {
            spec.max_bytes
        };
        while let Some(chunk) = field.chunk().await.map_err(|_| Fault::invalid())? {
            if bytes.len().saturating_add(chunk.len()) > max_bytes {
                return Err(payload_too_large());
            }
            bytes.extend_from_slice(&chunk);
        }
        let value = match spec.kind.as_str() {
            "text" => scalar_text(
                &spec.ty,
                String::from_utf8(bytes).map_err(|_| Fault::invalid())?,
            )
            .map_err(|_| Fault::invalid())?,
            "bytes" => json!(STANDARD.encode(bytes)),
            "file" if spec.retain_filename => {
                json!({"bytes": STANDARD.encode(bytes), "filename": filename, "media_type": media})
            }
            "file" => json!(STANDARD.encode(bytes)),
            _ => return Err(Fault::internal("invalid multipart part projection")),
        };
        data.push(value);
    }
    let mut fields = Map::new();
    for spec in &plan.multipart_parts {
        let target = if spec.target.is_empty() {
            &spec.name
        } else {
            &spec.target
        };
        match result.remove(spec.name.as_str()) {
            Some(list) if spec.multiple => {
                fields.insert(target.clone(), Value::Array(list));
            }
            Some(mut list) => {
                fields.insert(target.clone(), list.pop().expect("part has a value"));
            }
            None if spec.optional => {}
            None => return Err(Fault::invalid()),
        }
    }
    Ok(Value::Object(fields))
}

fn normalized_media_params(
    mime: &mime_guess::mime::Mime,
    ignore_boundary: bool,
) -> BTreeMap<String, String> {
    mime.params()
        .filter_map(|(name, value)| {
            let key = name.as_str().trim().to_ascii_lowercase();
            if ignore_boundary && key == "boundary" {
                return None;
            }
            let val = value.as_str().trim();
            if key == "charset" {
                let lower = val.to_ascii_lowercase();
                return (!lower.is_empty() && lower != "utf-8").then_some((key, lower));
            }
            Some((key, val.to_owned()))
        })
        .collect()
}

fn type_matches(range: &mime_guess::mime::Mime, target: &mime_guess::mime::Mime) -> Option<u8> {
    let (major, minor) = range.essence_str().split_once('/')?;
    let (target_major, target_minor) = target.essence_str().split_once('/')?;
    if (major == "*" && minor != "*")
        || (major != "*" && !major.eq_ignore_ascii_case(target_major))
        || (minor != "*" && !minor.eq_ignore_ascii_case(target_minor))
    {
        return None;
    }
    Some(if major == "*" {
        0
    } else if minor == "*" {
        1
    } else {
        2
    })
}

fn media_matches(pattern: &str, media: &str) -> bool {
    pattern
        .trim()
        .parse::<mime_guess::mime::Mime>()
        .ok()
        .zip(media.trim().parse::<mime_guess::mime::Mime>().ok())
        .is_some_and(|(range, target)| type_matches(&range, &target).is_some())
}

fn request_media_matches(actual: &mime_guess::mime::Mime, pattern: &str) -> bool {
    let Ok(expected) = pattern.trim().parse::<mime_guess::mime::Mime>() else {
        return false;
    };
    let ignore_boundary = actual
        .essence_str()
        .eq_ignore_ascii_case("multipart/form-data");
    type_matches(&expected, actual).is_some()
        && normalized_media_params(actual, ignore_boundary)
            == normalized_media_params(&expected, ignore_boundary)
}

pub(crate) fn negotiate_media<'a>(headers: &HeaderMap, produced: &'a [String]) -> Option<&'a str> {
    if produced.is_empty() {
        return None;
    }
    let mut accept_parts = Vec::new();
    for raw in headers.get_all("accept") {
        let text = raw.to_str().ok()?.trim();
        if !text.is_empty() {
            accept_parts.push(text);
        }
    }
    if accept_parts.is_empty() {
        return Some(produced[0].as_str());
    }
    let parsed_produced: Vec<mime_guess::mime::Mime> = produced
        .iter()
        .map(|c| c.parse())
        .collect::<std::result::Result<_, _>>()
        .ok()?;
    let mut best: Option<(&str, f64, u8, usize)> = None;
    for raw_range in accept_parts.join(",").split(',') {
        let range = raw_range.trim().parse::<mime_guess::mime::Mime>().ok()?;
        let weight = match range.get_param("q") {
            Some(q) => {
                Some(q.as_str().trim().parse::<f64>().ok()?).filter(|v| (0.0..=1.0).contains(v))?
            }
            None => 1.0,
        };
        let (major, minor) = range.essence_str().split_once('/')?;
        if major == "*" && minor != "*" {
            return None;
        }
        if weight == 0.0 {
            continue;
        }
        let mut accepted = normalized_media_params(&range, false);
        accepted.remove("q");
        for (order, (candidate, target)) in produced.iter().zip(&parsed_produced).enumerate() {
            let Some(spec) = type_matches(&range, target) else {
                continue;
            };
            let prod_params = normalized_media_params(target, false);
            if !accepted.iter().all(|(k, v)| prod_params.get(k) == Some(v)) {
                continue;
            }
            let better = best.is_none_or(|(bm, bw, bs, bo)| {
                (weight, spec, Reverse(order)) > (bw, bs, Reverse(bo))
                    || ((weight, spec, order) == (bw, bs, bo) && candidate.as_str() < bm)
            });
            if better {
                best = Some((candidate.as_str(), weight, spec, order));
            }
        }
    }
    best.map(|(candidate, _, _, _)| candidate)
}

fn selection(payload: &Value, select: &Selection) -> Result<Option<Value>, Fault> {
    let mut value = payload;
    for (index, part) in select.path.iter().enumerate() {
        match value.get(part) {
            Some(next) => value = next,
            None if index + 1 == select.path.len() && select.default_empty => {
                return Ok(Some(json!("")));
            }
            None if index + 1 == select.path.len() && select.optional => return Ok(None),
            None => {
                return Err(Fault::internal(
                    "response projection missing declared field",
                ));
            }
        }
    }
    Ok(Some(value.clone()))
}

pub(crate) fn not_acceptable() -> Fault {
    Fault::new(
        406,
        "transport.not_acceptable",
        "no acceptable response representation",
    )
}

pub(crate) fn encode_response(
    plan: &ResponsePlan,
    outcome: Outcome,
    request: &HeaderMap,
) -> Result<Reply, Fault> {
    let status = StatusCode::from_u16(plan.status).map_err(Fault::internal)?;
    let mut response = empty(status);
    if plan.stream != outcome.stream.is_some() || plan.events || outcome.events.is_some() {
        return Err(Fault::internal(
            "worker's response mode differs from mapping",
        ));
    }
    if !plan.codec.is_empty() {
        let media = negotiate_media(request, &plan.media).ok_or_else(not_acceptable)?;
        header(response.headers_mut(), "content-type", media);
        if let Some(stream) = outcome.stream {
            if plan.options.max_bytes > 0 && stream.length() > plan.options.max_bytes {
                return Err(Fault::internal("response stream exceeds body limit"));
            }
            let length = usize::try_from(stream.length()).unwrap_or(usize::MAX);
            if negotiate_gzip(plan, request, &mut response, length)? {
                header(response.headers_mut(), "content-encoding", "gzip");
                *response.body_mut() = GzipStream::new(stream).boxed_unsync();
            } else {
                header(
                    response.headers_mut(),
                    "content-length",
                    &stream.length().to_string(),
                );
                *response.body_mut() = stream.boxed_unsync();
            }
        } else {
            let selected = selection(&outcome.payload, &plan.body)?
                .ok_or_else(|| Fault::internal("response body is missing"))?;
            let mut data = match plan.codec.as_str() {
                "json" | "problem_json" => values::encode(&selected).into_bytes(),
                "text" => selected
                    .as_str()
                    .ok_or_else(|| Fault::internal("text response is not a string"))?
                    .as_bytes()
                    .to_vec(),
                "bytes" => STANDARD
                    .decode(selected.as_str().unwrap_or_default())
                    .map_err(Fault::internal)?,
                _ => return Err(Fault::internal("unknown response codec")),
            };
            if plan.options.max_bytes > 0 && data.len() as u64 > plan.options.max_bytes {
                return Err(Fault::internal("response body exceeds declared limit"));
            }
            if negotiate_gzip(plan, request, &mut response, data.len())? {
                let mut compressor = GzEncoder::new(Vec::new(), Compression::default());
                compressor.write_all(&data).map_err(Fault::internal)?;
                data = compressor.finish().map_err(Fault::internal)?;
                header(response.headers_mut(), "content-encoding", "gzip");
            }
            header(
                response.headers_mut(),
                "content-length",
                &data.len().to_string(),
            );
            *response.body_mut() = body(data);
        }
    }
    apply_response_headers_and_cookies(&mut response, plan, &outcome.payload)?;
    Ok(response)
}

pub(crate) fn apply_response_headers_and_cookies(
    response: &mut Reply,
    plan: &ResponsePlan,
    payload: &Value,
) -> Result<(), Fault> {
    for spec in &plan.headers {
        let Some(value) = selection(payload, &spec.value)? else {
            continue;
        };
        let name = HeaderName::from_bytes(spec.name.as_bytes()).map_err(Fault::internal)?;
        let strings = match (spec.encoding.as_str(), value) {
            ("json", value) => vec![values::encode(&value)],
            ("comma", Value::Array(values)) => {
                vec![values.iter().map(wire_text).collect::<Vec<_>>().join(",")]
            }
            (_, Value::Array(values)) => values.iter().map(wire_text).collect(),
            (_, value) => vec![wire_text(&value)],
        };
        for text in strings {
            response.headers_mut().append(
                name.clone(),
                HeaderValue::from_str(&text).map_err(Fault::internal)?,
            );
        }
    }
    for spec in &plan.cookies {
        let Some(value) = selection(payload, &spec.value)? else {
            continue;
        };
        let cookie = &spec.cookie;
        let encoded: String = wire_text(&value)
            .bytes()
            .map(|b| {
                if b.is_ascii_alphanumeric() || b"-._~".contains(&b) {
                    char::from(b).to_string()
                } else {
                    format!("%{b:02X}")
                }
            })
            .collect();
        let path = if cookie.path.is_empty() {
            "/"
        } else {
            &cookie.path
        };
        let mut field = format!("{}={encoded}; Path={path}", cookie.name);
        if !cookie.domain.is_empty() {
            field.push_str(&format!(
                "; Domain={}",
                cookie.domain.trim_start_matches('.')
            ));
        }
        if !cookie.expires.is_empty() {
            use time::{OffsetDateTime, UtcOffset, format_description::well_known::Rfc3339};
            let exp = OffsetDateTime::parse(&cookie.expires, &Rfc3339)
                .map_err(Fault::internal)?
                .to_offset(UtcOffset::UTC);
            field.push_str(&format!(
                "; Expires={}, {:02} {} {:04} {:02}:{:02}:{:02} GMT",
                &exp.weekday().to_string()[..3],
                exp.day(),
                &exp.month().to_string()[..3],
                exp.year(),
                exp.hour(),
                exp.minute(),
                exp.second()
            ));
        }
        if cookie.max_age != 0 {
            field.push_str(&format!("; Max-Age={}", cookie.max_age.max(0)));
        }
        if cookie.http_only {
            field.push_str("; HttpOnly");
        }
        if cookie.secure {
            field.push_str("; Secure");
        }
        if let Some(v) = match cookie.same_site {
            2 => Some("Lax"),
            3 => Some("Strict"),
            4 => Some("None"),
            _ => None,
        } {
            field.push_str(&format!("; SameSite={v}"));
        }
        response.headers_mut().append(
            "set-cookie",
            HeaderValue::from_str(&field).map_err(Fault::internal)?,
        );
    }
    Ok(())
}

fn wire_text(value: &Value) -> String {
    value
        .as_str()
        .map(str::to_owned)
        .unwrap_or_else(|| values::encode(value))
}

fn negotiate_gzip(
    plan: &ResponsePlan,
    request: &HeaderMap,
    response: &mut Reply,
    payload_len: usize,
) -> Result<bool, Fault> {
    let mut gzip_allowed = false;
    for algorithm in &plan.options.compression_algorithms {
        if !algorithm.trim().eq_ignore_ascii_case("gzip") {
            return Err(Fault::internal("unsupported configured response encoding"));
        }
        gzip_allowed = true;
    }
    if gzip_allowed {
        response
            .headers_mut()
            .append("vary", HeaderValue::from_static("Accept-Encoding"));
    }
    let mut header_parts = Vec::new();
    for raw in request.get_all("accept-encoding") {
        let text = raw.to_str().map_err(|_| not_acceptable())?.trim();
        if !text.is_empty() {
            header_parts.push(text);
        }
    }
    if header_parts.is_empty() {
        return Ok(false);
    }
    let (mut gzip_q, mut id_q) = (0.0_f64, 1.0_f64);
    let (mut gzip_explicit, mut id_explicit) = (false, false);
    let mut wildcard: Option<f64> = None;
    for field in header_parts.join(",").split(',') {
        let (raw_name, params) = field
            .trim()
            .split_once(';')
            .map_or((field.trim(), None), |(name, rest)| {
                (name.trim(), Some(rest))
            });
        let name = raw_name.to_ascii_lowercase();
        let mut q = 1.0_f64;
        if let Some(params) = params {
            for param in params.split(';') {
                let (key, value) = param.trim().split_once('=').ok_or_else(not_acceptable)?;
                if !key.trim().eq_ignore_ascii_case("q") {
                    return Err(not_acceptable());
                }
                let parsed = value.trim().parse::<f64>().map_err(|_| not_acceptable())?;
                if !(0.0..=1.0).contains(&parsed) {
                    return Err(not_acceptable());
                }
                q = parsed;
            }
        }
        match name.as_str() {
            "*" => wildcard = Some(q),
            "gzip" => {
                gzip_q = q;
                gzip_explicit = true;
            }
            "identity" => {
                id_q = q;
                id_explicit = true;
            }
            _ => {}
        }
    }
    if let Some(q) = wildcard {
        if !gzip_explicit {
            gzip_q = q;
        }
        if !id_explicit {
            id_q = q;
        }
    }
    if gzip_allowed && gzip_q > 0.0 && (id_q <= 0.0 || gzip_q >= id_q) {
        return Ok(id_q <= 0.0 || payload_len >= plan.options.compression_threshold);
    }
    if id_q > 0.0 {
        return Ok(false);
    }
    Err(not_acceptable())
}

#[cfg(test)]
#[path = "http_codec_test.rs"]
mod tests;
