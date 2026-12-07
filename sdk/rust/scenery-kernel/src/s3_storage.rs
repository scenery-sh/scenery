//! An S3-compatible object store behind the Worker ABI storage capability:
//! AWS S3, Cloudflare R2, MinIO, and Google Cloud Storage interoperability.
//! Requests are signed with AWS Signature Version 4.
//!
//! A store keeps its objects beneath `<prefix><store>/shared/` or, for a
//! tenant-scoped store, `<prefix><store>/tenants/<base64url(tenant)>/`, so
//! neither another store nor another tenant can address them.

use std::collections::{BTreeMap, VecDeque};
use std::fmt::Display;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Duration;

use anyhow::{Context, Result, ensure};
use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use bytes::Bytes;
use http_body_util::{BodyExt, StreamBody};
use hyper::body::{Body, Frame};
use hyper::header::{HeaderName, HeaderValue};
use hyper::{HeaderMap, Method, Request, StatusCode};
use percent_encoding::{AsciiSet, NON_ALPHANUMERIC, utf8_percent_encode};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use time::OffsetDateTime;
use time::macros::format_description;
use tokio::io::{AsyncSeekExt, AsyncWriteExt};
use tokio_util::io::ReaderStream;
use url::Url;

use crate::config::Lookup;
use crate::host::{Fault, Reply, empty, header, json_reply, stamp};
use crate::local_storage::{Selection, get_usize, object_reply, path_valid, user_metadata};
use crate::process::hex;
use crate::values;

/// SigV4 leaves only RFC 3986 unreserved characters unencoded.
const UNRESERVED: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'.')
    .remove(b'_')
    .remove(b'~');
const EMPTY_PAYLOAD: &str = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";
const SHA256_HEADER: &str = "x-amz-meta-sha256";
const METADATA_HEADER: &str = "x-amz-meta-metadata";
const CURSOR_LIMIT: usize = 12 << 10;
const LIST_LIMIT: usize = 4 << 20;

/// The static credentials a request is signed with.
#[derive(Clone)]
pub(crate) struct Credentials {
    pub access_key_id: String,
    pub secret_access_key: String,
    pub session_token: Option<String>,
}

/// One configured bucket and the key prefix its stores share.
#[derive(Clone)]
pub(crate) struct Bucket {
    endpoint: Url,
    region: String,
    bucket: String,
    path_style: bool,
    prefix: String,
    credentials: Credentials,
}

impl Bucket {
    /// Reads a store of kind `s3`. Without `access_key_id` in the store the
    /// standard `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and
    /// `AWS_SESSION_TOKEN` variables supply the credentials.
    pub(crate) fn from_config(store: &Value, lookup: Lookup) -> Result<Self> {
        let text = |field: &str| -> Result<Option<String>> {
            match &store[field] {
                Value::Null => Ok(None),
                Value::String(value) if !value.is_empty() => Ok(Some(value.clone())),
                _ => anyhow::bail!("storage field {field} must be a non-empty string"),
            }
        };
        let region = text("region")?.context("storage field region is required")?;
        let bucket = text("bucket")?.context("storage field bucket is required")?;
        ensure!(
            bucket.len() <= 255
                && bucket
                    .bytes()
                    .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'.' | b'_')),
            "storage field bucket is not a valid bucket name"
        );
        let configured = text("endpoint")?;
        let endpoint = match &configured {
            Some(endpoint) => {
                Url::parse(endpoint).context("storage field endpoint is not a URL")?
            }
            None => Url::parse(&format!("https://s3.{region}.amazonaws.com"))
                .context("storage field region is invalid")?,
        };
        ensure!(
            matches!(endpoint.scheme(), "http" | "https")
                && endpoint.host_str().is_some()
                && endpoint.username().is_empty()
                && endpoint.password().is_none()
                && endpoint.path() == "/"
                && endpoint.query().is_none()
                && endpoint.fragment().is_none(),
            "storage field endpoint must be an http or https origin without credentials or path"
        );
        // A custom endpoint (MinIO, R2, GCS) addresses buckets by path,
        // which needs no wildcard DNS or certificate; AWS uses virtual hosts.
        let path_style = match &store["path_style"] {
            Value::Null => configured.is_some(),
            Value::Bool(value) => *value,
            _ => anyhow::bail!("storage field path_style must be a boolean"),
        };
        let mut prefix = text("prefix")?.unwrap_or_default();
        ensure!(
            path_valid(&prefix, true),
            "storage field prefix is not a valid key prefix"
        );
        if !prefix.is_empty() && !prefix.ends_with('/') {
            prefix.push('/');
        }
        let variable = |name: &str| lookup(name).and_then(|value| value.into_string().ok());
        let credentials = match text("access_key_id")? {
            Some(access_key_id) => Credentials {
                access_key_id,
                secret_access_key: text("secret_access_key")?
                    .context("storage field secret_access_key is required")?,
                session_token: text("session_token")?,
            },
            None => Credentials {
                access_key_id: variable("AWS_ACCESS_KEY_ID")
                    .filter(|value| !value.is_empty())
                    .context("storage needs access_key_id or AWS_ACCESS_KEY_ID")?,
                secret_access_key: variable("AWS_SECRET_ACCESS_KEY")
                    .filter(|value| !value.is_empty())
                    .context("storage needs secret_access_key or AWS_SECRET_ACCESS_KEY")?,
                session_token: variable("AWS_SESSION_TOKEN").filter(|value| !value.is_empty()),
            },
        };
        Ok(Self {
            endpoint,
            region,
            bucket,
            path_style,
            prefix,
            credentials,
        })
    }

    /// The URL of one object, or of the bucket when `object` is `None`.
    fn url(&self, object: Option<&str>, query: &[(&str, &str)]) -> Url {
        let mut url = self.endpoint.clone();
        let mut path = String::new();
        if self.path_style {
            path.push('/');
            path.push_str(&encode(&self.bucket));
        } else {
            let host = format!(
                "{}.{}",
                self.bucket,
                self.endpoint.host_str().unwrap_or_default()
            );
            url.set_host(Some(&host)).expect("valid bucket host");
        }
        if let Some(object) = object {
            path.push('/');
            let segments: Vec<_> = object.split('/').map(encode).collect();
            path.push_str(&segments.join("/"));
        } else if path.is_empty() {
            path.push('/');
        }
        url.set_path(&path);
        let query = canonical_query(query);
        url.set_query((!query.is_empty()).then_some(query.as_str()));
        url
    }

    async fn send(
        &self,
        method: Method,
        url: Url,
        mut headers: HeaderMap,
        payload: &str,
        body: Option<reqwest::Body>,
    ) -> Result<reqwest::Response, Fault> {
        sign(
            &method,
            &url,
            &mut headers,
            payload,
            &self.credentials,
            &self.region,
            OffsetDateTime::now_utc(),
        );
        let mut request = client().request(method, url).headers(headers);
        if let Some(body) = body {
            request = request.body(body);
        }
        request.send().await.map_err(|error| {
            eprintln!("storage backend is unreachable: {}", error.without_url());
            unavailable()
        })
    }

    async fn head(&self, object: &str) -> Result<Option<HeaderMap>, Fault> {
        let url = self.url(Some(object), &[]);
        let response = self
            .send(Method::HEAD, url, HeaderMap::new(), EMPTY_PAYLOAD, None)
            .await?;
        match response.status() {
            StatusCode::NOT_FOUND => Ok(None),
            status if status.is_success() => Ok(Some(response.headers().clone())),
            _ => Err(failure(response).await),
        }
    }

    pub(crate) fn same_bucket(&self, other: &Self) -> bool {
        self.endpoint == other.endpoint
            && self.region == other.region
            && self.bucket == other.bucket
            && self.path_style == other.path_style
            && self.prefix == other.prefix
    }

    pub(crate) fn staging_object_key(&self, staging_id: &str) -> String {
        format!("{}_staging/{staging_id}", self.prefix)
    }

    pub(crate) async fn delete_raw(&self, object: &str) -> Result<(), Fault> {
        let url = self.url(Some(object), &[]);
        let response = self
            .send(Method::DELETE, url, HeaderMap::new(), EMPTY_PAYLOAD, None)
            .await?;
        if !response.status().is_success() && response.status() != StatusCode::NOT_FOUND {
            return Err(failure(response).await);
        }
        Ok(())
    }

    pub(crate) async fn read_raw_stream(
        &self,
        object: &str,
    ) -> Result<
        std::pin::Pin<
            Box<dyn futures_util::Stream<Item = std::result::Result<Bytes, reqwest::Error>> + Send>,
        >,
        Fault,
    > {
        let url = self.url(Some(object), &[]);
        let response = self
            .send(Method::GET, url, HeaderMap::new(), EMPTY_PAYLOAD, None)
            .await?;
        if !response.status().is_success() {
            return Err(failure(response).await);
        }
        Ok(Box::pin(response.bytes_stream()))
    }

    fn copy_source_header(&self, object: &str) -> String {
        let encoded_object = object
            .split('/')
            .map(encode)
            .collect::<Vec<_>>()
            .join("/");
        format!("/{}/{}", encode(&self.bucket), encoded_object)
    }
}

pub(crate) const S3_MULTIPART_PART_BYTES: usize = 5 << 20;

/// Streams incoming HTTP upload chunks to an S3 staging object without
/// buffering the full payload in RAM. Payloads below `part_size` (5 MiB) are
/// written with a single PUT on finish; larger payloads stream as S3 multipart
/// upload parts and abort cleanly on error or drop.
pub(crate) struct S3StagingWriter {
    bucket: std::sync::Arc<Bucket>,
    object_key: String,
    content_type: String,
    part_size: usize,
    part_buf: Vec<u8>,
    upload_id: Option<String>,
    parts: Vec<(u32, String)>,
    hash: Sha256,
    size: u64,
    finished: bool,
}

impl S3StagingWriter {
    pub(crate) fn new(
        bucket: std::sync::Arc<Bucket>,
        object_key: String,
        content_type: String,
    ) -> Self {
        Self::with_part_size(bucket, object_key, content_type, S3_MULTIPART_PART_BYTES)
    }

    pub(crate) fn with_part_size(
        bucket: std::sync::Arc<Bucket>,
        object_key: String,
        content_type: String,
        part_size: usize,
    ) -> Self {
        Self {
            bucket,
            object_key,
            content_type,
            part_size: part_size.max(1),
            part_buf: Vec::new(),
            upload_id: None,
            parts: Vec::new(),
            hash: Sha256::new(),
            size: 0,
            finished: false,
        }
    }

    pub(crate) async fn write_chunk(&mut self, chunk: &[u8]) -> Result<(), Fault> {
        if chunk.is_empty() {
            return Ok(());
        }
        self.size = self
            .size
            .checked_add(chunk.len() as u64)
            .ok_or_else(Fault::invalid)?;
        self.hash.update(chunk);
        self.part_buf.extend_from_slice(chunk);
        while self.part_buf.len() >= self.part_size {
            if self.upload_id.is_none() {
                self.start_multipart().await?;
            }
            let tail = self.part_buf.split_off(self.part_size);
            let part = std::mem::replace(&mut self.part_buf, tail);
            self.upload_part(part).await?;
        }
        Ok(())
    }

    async fn start_multipart(&mut self) -> Result<(), Fault> {
        let url = self.bucket.url(Some(&self.object_key), &[("uploads", "")]);
        let mut headers = HeaderMap::new();
        header(&mut headers, "content-type", &self.content_type);
        let response = self
            .bucket
            .send(Method::POST, url, headers, EMPTY_PAYLOAD, None)
            .await?;
        if !response.status().is_success() {
            return Err(failure(response).await);
        }
        let xml = read_text(response, 64 << 10).await?;
        let upload_id = element(&xml, "UploadId")
            .map(unescape)
            .filter(|id| !id.is_empty())
            .ok_or_else(|| Fault::internal("S3 CreateMultipartUpload omitted UploadId"))?;
        self.upload_id = Some(upload_id);
        Ok(())
    }

    async fn upload_part(&mut self, data: Vec<u8>) -> Result<(), Fault> {
        let upload_id = self
            .upload_id
            .as_deref()
            .ok_or_else(|| Fault::internal("missing S3 multipart upload id"))?;
        let part_number = u32::try_from(self.parts.len() + 1)
            .ok()
            .filter(|&n| n <= 10_000)
            .ok_or_else(|| Fault::new(413, "transport.payload_too_large", "upload exceeds S3 part limit"))?;
        let part_num_str = part_number.to_string();
        let url = self.bucket.url(
            Some(&self.object_key),
            &[("partNumber", part_num_str.as_str()), ("uploadId", upload_id)],
        );
        let digest = hex(&Sha256::digest(&data));
        let mut headers = HeaderMap::new();
        header(&mut headers, "content-length", &data.len().to_string());
        let response = self
            .bucket
            .send(Method::PUT, url, headers, &digest, Some(reqwest::Body::from(data)))
            .await?;
        if !response.status().is_success() {
            return Err(failure(response).await);
        }
        let etag = response
            .headers()
            .get("etag")
            .and_then(|v| v.to_str().ok())
            .unwrap_or_default()
            .to_owned();
        self.parts.push((part_number, etag));
        Ok(())
    }

    pub(crate) async fn finish(
        mut self,
    ) -> Result<(u64, String, std::sync::Arc<Bucket>, String), Fault> {
        let digest = hex(&self.hash.clone().finalize());
        if let Some(upload_id) = self.upload_id.clone() {
            if !self.part_buf.is_empty() {
                let remaining = std::mem::take(&mut self.part_buf);
                self.upload_part(remaining).await?;
            }
            let mut xml = String::from("<CompleteMultipartUpload>");
            for (number, etag) in &self.parts {
                xml.push_str(&format!(
                    "<Part><PartNumber>{number}</PartNumber><ETag>{etag}</ETag></Part>"
                ));
            }
            xml.push_str("</CompleteMultipartUpload>");
            let xml_bytes = xml.into_bytes();
            let xml_digest = hex(&Sha256::digest(&xml_bytes));
            let url = self
                .bucket
                .url(Some(&self.object_key), &[("uploadId", upload_id.as_str())]);
            let mut headers = HeaderMap::new();
            header(&mut headers, "content-type", "application/xml");
            header(&mut headers, "content-length", &xml_bytes.len().to_string());
            // Arm a DeleteObject cleanup guard BEFORE sending CompleteMultipartUpload.
            // If the response is lost, fails, or the future is cancelled mid-await,
            // S3 may or may not have completed the upload: Drop on this guard
            // enqueues DeleteObject for the staged key while Drop on S3StagingWriter
            // (with self.upload_id still set) also enqueues AbortMultipartUpload.
            let mut staged_delete_guard = PendingS3CleanupGuard::new(S3CleanupTask::DeleteObject {
                bucket: self.bucket.clone(),
                object_key: self.object_key.clone(),
            });
            let response = self
                .bucket
                .send(
                    Method::POST,
                    url,
                    headers,
                    &xml_digest,
                    Some(reqwest::Body::from(xml_bytes)),
                )
                .await?;
            if !response.status().is_success() {
                return Err(failure(response).await);
            }
            // Per AWS S3 API docs, CompleteMultipartUpload can return HTTP 200
            // with an XML <Error> body. Keep `self.upload_id` and
            // `staged_delete_guard` armed until the XML response is strictly
            // parsed and contains a valid <ETag>.
            let body_xml = read_text(response, 64 << 10).await?;
            parse_s3_200_etag(
                &body_xml,
                "CompleteMultipartUpload",
                "CompleteMultipartUploadResult",
            )?;
            self.upload_id = None;
            staged_delete_guard.disarm();
        } else {
            let data = std::mem::take(&mut self.part_buf);
            let mut headers = HeaderMap::new();
            header(&mut headers, "content-type", &self.content_type);
            header(&mut headers, "content-length", &data.len().to_string());
            header(&mut headers, SHA256_HEADER, &digest);
            let url = self.bucket.url(Some(&self.object_key), &[]);
            // Arm a DeleteObject cleanup guard BEFORE sending the final single PUT
            // so a lost response or mid-await cancellation cleans up any object
            // that S3 already persisted in `_staging/`.
            let mut staged_delete_guard = PendingS3CleanupGuard::new(S3CleanupTask::DeleteObject {
                bucket: self.bucket.clone(),
                object_key: self.object_key.clone(),
            });
            let response = self
                .bucket
                .send(
                    Method::PUT,
                    url,
                    headers,
                    &digest,
                    Some(reqwest::Body::from(data)),
                )
                .await?;
            if !response.status().is_success() {
                return Err(failure(response).await);
            }
            staged_delete_guard.disarm();
        }
        self.finished = true;
        Ok((self.size, digest, self.bucket.clone(), self.object_key.clone()))
    }

    pub(crate) async fn abort(mut self) {
        self.finished = true;
        if let Some(upload_id) = self.upload_id.take() {
            abort_multipart_with_retry(self.bucket.clone(), self.object_key.clone(), upload_id)
                .await;
        }
    }
}

impl Drop for S3StagingWriter {
    fn drop(&mut self) {
        if !self.finished
            && let Some(upload_id) = self.upload_id.take()
        {
            enqueue_abort_multipart(self.bucket.clone(), self.object_key.clone(), upload_id);
        }
    }
}

const S3_CLEANUP_QUEUE_CAPACITY: usize = 1024;
const S3_CLEANUP_MAX_ATTEMPTS: usize = 5;
const S3_CLEANUP_BASE_BACKOFF: Duration = Duration::from_millis(200);

pub(crate) enum S3CleanupTask {
    DeleteObject {
        bucket: Arc<Bucket>,
        object_key: String,
    },
    AbortMultipart {
        bucket: Arc<Bucket>,
        object_key: String,
        upload_id: String,
    },
}

struct S3CleanupQueue {
    pending: Mutex<VecDeque<S3CleanupTask>>,
    worker_running: AtomicBool,
}

impl S3CleanupQueue {
    fn global() -> &'static Self {
        static QUEUE: OnceLock<S3CleanupQueue> = OnceLock::new();
        QUEUE.get_or_init(|| S3CleanupQueue {
            pending: Mutex::new(VecDeque::new()),
            worker_running: AtomicBool::new(false),
        })
    }

    fn enqueue(&self, task: S3CleanupTask) {
        {
            let mut queue = self.pending.lock().expect("s3 cleanup queue mutex");
            if queue.len() >= S3_CLEANUP_QUEUE_CAPACITY {
                eprintln!(
                    "storage S3 cleanup retry queue full ({S3_CLEANUP_QUEUE_CAPACITY}); dropping cleanup task"
                );
                return;
            }
            queue.push_back(task);
        }
        self.ensure_worker();
    }

    fn ensure_worker(&self) {
        let Ok(handle) = tokio::runtime::Handle::try_current() else {
            return;
        };
        if self
            .worker_running
            .compare_exchange(false, true, Ordering::AcqRel, Ordering::Acquire)
            .is_err()
        {
            return;
        }
        handle.spawn(async {
            struct WorkerGuard {
                disarmed: bool,
            }
            impl Drop for WorkerGuard {
                fn drop(&mut self) {
                    if !self.disarmed {
                        S3CleanupQueue::global()
                            .worker_running
                            .store(false, Ordering::Release);
                    }
                }
            }
            let mut guard = WorkerGuard { disarmed: false };
            loop {
                let next = {
                    let mut pending = S3CleanupQueue::global()
                        .pending
                        .lock()
                        .expect("s3 cleanup queue mutex");
                    if let Some(task) = pending.pop_front() {
                        Some(task)
                    } else {
                        // Clear worker_running while holding the queue mutex so
                        // a concurrent enqueue never misses spawning a worker.
                        S3CleanupQueue::global()
                            .worker_running
                            .store(false, Ordering::Release);
                        guard.disarmed = true;
                        None
                    }
                };
                let Some(task) = next else {
                    break;
                };
                run_s3_cleanup_with_retry(task, S3_CLEANUP_MAX_ATTEMPTS, S3_CLEANUP_BASE_BACKOFF)
                    .await;
            }
        });
    }
}

/// RAII guard created before the first `.await` of an S3 cleanup operation
/// (`DeleteObject` or `AbortMultipartUpload`). Disarmed only after the remote
/// cleanup definitively succeeds; if the future is dropped/cancelled mid-await
/// or fails, `Drop` hands the cleanup task to the bounded background retry queue.
struct PendingS3CleanupGuard {
    task: Option<S3CleanupTask>,
}

impl PendingS3CleanupGuard {
    fn new(task: S3CleanupTask) -> Self {
        Self { task: Some(task) }
    }

    fn task(&self) -> &S3CleanupTask {
        self.task.as_ref().expect("pending S3 cleanup task")
    }

    fn disarm(&mut self) {
        self.task = None;
    }
}

impl Drop for PendingS3CleanupGuard {
    fn drop(&mut self) {
        if let Some(task) = self.task.take() {
            S3CleanupQueue::global().enqueue(task);
        }
    }
}

async fn execute_s3_cleanup_once(task: &S3CleanupTask) -> bool {
    match task {
        S3CleanupTask::DeleteObject { bucket, object_key } => {
            bucket.delete_raw(object_key).await.is_ok()
        }
        S3CleanupTask::AbortMultipart {
            bucket,
            object_key,
            upload_id,
        } => {
            let url = bucket.url(Some(object_key), &[("uploadId", upload_id.as_str())]);
            match bucket
                .send(Method::DELETE, url, HeaderMap::new(), EMPTY_PAYLOAD, None)
                .await
            {
                Ok(resp) => resp.status().is_success() || resp.status() == StatusCode::NOT_FOUND,
                Err(_) => false,
            }
        }
    }
}

async fn run_s3_cleanup_with_retry(
    task: S3CleanupTask,
    max_attempts: usize,
    base_backoff: Duration,
) -> bool {
    let attempts = max_attempts.max(1);
    for attempt in 0..attempts {
        if attempt > 0 {
            let shift = (attempt - 1).min(5) as u32;
            tokio::time::sleep(base_backoff.saturating_mul(1u32 << shift)).await;
        }
        if execute_s3_cleanup_once(&task).await {
            return true;
        }
    }
    match &task {
        S3CleanupTask::DeleteObject { object_key, .. } => {
            eprintln!(
                "storage S3 staged object delete failed after {attempts} attempts: {object_key}"
            );
        }
        S3CleanupTask::AbortMultipart {
            object_key,
            upload_id,
            ..
        } => {
            eprintln!(
                "storage S3 multipart abort failed after {attempts} attempts: {object_key} ({upload_id})"
            );
        }
    }
    false
}

pub(crate) async fn delete_raw_with_retry(bucket: Arc<Bucket>, object_key: String) {
    let mut guard = PendingS3CleanupGuard::new(S3CleanupTask::DeleteObject { bucket, object_key });
    if execute_s3_cleanup_once(guard.task()).await {
        guard.disarm();
    }
}

pub(crate) fn enqueue_delete_raw(bucket: Arc<Bucket>, object_key: String) {
    S3CleanupQueue::global().enqueue(S3CleanupTask::DeleteObject { bucket, object_key });
}

async fn abort_multipart_with_retry(bucket: Arc<Bucket>, object_key: String, upload_id: String) {
    let mut guard = PendingS3CleanupGuard::new(S3CleanupTask::AbortMultipart {
        bucket,
        object_key,
        upload_id,
    });
    if execute_s3_cleanup_once(guard.task()).await {
        guard.disarm();
    }
}

fn enqueue_abort_multipart(bucket: Arc<Bucket>, object_key: String, upload_id: String) {
    S3CleanupQueue::global().enqueue(S3CleanupTask::AbortMultipart {
        bucket,
        object_key,
        upload_id,
    });
}

/// Strictly validates the XML structure of an S3 200 OK response for operations
/// (`CopyObject`, `CompleteMultipartUpload`) that can return HTTP 200 with an
/// XML `<Error>` body or a truncated response. Verifies well-formed XML tags,
/// optional `<?xml ...?>` prolog, exact root element (`expected_root`, never
/// `Error`) with matching closing tag, no trailing content, and a non-empty
/// direct `<ETag>` child element.
fn parse_s3_200_etag(xml: &str, op: &str, expected_root: &str) -> Result<String, Fault> {
    let malformed = |reason: &str| Fault::internal(format!("S3 {op} returned invalid XML: {reason}"));
    let src = xml.strip_prefix('\u{feff}').unwrap_or(xml);
    let bytes = src.as_bytes();
    let mut pos = 0usize;

    let skip_ws = |pos: &mut usize| {
        while *pos < bytes.len() && matches!(bytes[*pos], b' ' | b'\t' | b'\r' | b'\n') {
            *pos += 1;
        }
    };
    let is_name_char = |b: u8| {
        b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-' | b'.' | b':')
    };
    let is_name_start = |b: u8| b.is_ascii_alphabetic() || matches!(b, b'_' | b':');
    fn local_name(name: &str) -> &str {
        name.rsplit_once(':').map_or(name, |(_, local)| local)
    }

    // Optional prolog: whitespace, <?xml ...?> processing instructions, and <!-- ... --> comments.
    loop {
        skip_ws(&mut pos);
        if src[pos..].starts_with("<?") {
            let Some(end) = src[pos + 2..].find("?>") else {
                return Err(malformed("unclosed XML declaration"));
            };
            pos += 2 + end + 2;
        } else if src[pos..].starts_with("<!--") {
            let Some(end) = src[pos + 4..].find("-->") else {
                return Err(malformed("unclosed XML comment"));
            };
            pos += 4 + end + 3;
        } else {
            break;
        }
    }

    // Helper to parse an opening tag `<Name attr="val" ...>` or self-closing `<Name .../>`.
    let parse_open_tag = |pos: &mut usize| -> Result<(&str, bool), Fault> {
        if *pos >= bytes.len() || bytes[*pos] != b'<' {
            return Err(malformed("expected opening tag"));
        }
        *pos += 1;
        let name_start = *pos;
        if *pos >= bytes.len() || !is_name_start(bytes[*pos]) {
            return Err(malformed("invalid tag name"));
        }
        *pos += 1;
        while *pos < bytes.len() && is_name_char(bytes[*pos]) {
            *pos += 1;
        }
        let name = &src[name_start..*pos];
        loop {
            let had_ws = *pos < bytes.len() && matches!(bytes[*pos], b' ' | b'\t' | b'\r' | b'\n');
            skip_ws(pos);
            if *pos >= bytes.len() {
                return Err(malformed("unclosed opening tag"));
            }
            if src[*pos..].starts_with("/>") {
                *pos += 2;
                return Ok((name, true));
            }
            if bytes[*pos] == b'>' {
                *pos += 1;
                return Ok((name, false));
            }
            if !had_ws {
                return Err(malformed("missing whitespace before attribute"));
            }
            // Parse attribute: name = "value" | 'value'
            if !is_name_start(bytes[*pos]) {
                return Err(malformed("invalid attribute name"));
            }
            *pos += 1;
            while *pos < bytes.len() && is_name_char(bytes[*pos]) {
                *pos += 1;
            }
            skip_ws(pos);
            if *pos >= bytes.len() || bytes[*pos] != b'=' {
                return Err(malformed("expected '=' after attribute name"));
            }
            *pos += 1;
            skip_ws(pos);
            if *pos >= bytes.len() || !matches!(bytes[*pos], b'"' | b'\'') {
                return Err(malformed("expected quoted attribute value"));
            }
            let quote = bytes[*pos];
            *pos += 1;
            let mut closed = false;
            while *pos < bytes.len() {
                let b = bytes[*pos];
                if b == b'<' {
                    return Err(malformed("unescaped '<' in attribute value"));
                }
                *pos += 1;
                if b == quote {
                    closed = true;
                    break;
                }
            }
            if !closed {
                return Err(malformed("unclosed attribute value"));
            }
        }
    };

    if pos >= bytes.len() || bytes[pos] != b'<' || src[pos..].starts_with("</") || src[pos..].starts_with("<!") {
        return Err(malformed("missing root element"));
    }
    let (root_name, root_self_closing) = parse_open_tag(&mut pos)?;
    let root_local = local_name(root_name);
    let is_error_root = root_local == "Error";
    if !is_error_root && root_local != expected_root {
        return Err(malformed(&format!("unexpected root element <{root_name}>")));
    }

    let mut stack: Vec<&str> = Vec::new();
    if !root_self_closing {
        stack.push(root_name);
    }

    let mut etag: Option<String> = None;
    let mut error_code: Option<String> = None;
    let mut capture: Option<(&'static str, String)> = None;

    while !stack.is_empty() {
        if pos >= bytes.len() {
            return Err(malformed("truncated XML before closing root tag"));
        }
        if src[pos..].starts_with("<!--") {
            let Some(end) = src[pos + 4..].find("-->") else {
                return Err(malformed("unclosed XML comment"));
            };
            pos += 4 + end + 3;
        } else if src[pos..].starts_with("<![CDATA[") {
            let Some(end) = src[pos + 9..].find("]]>") else {
                return Err(malformed("unclosed CDATA section"));
            };
            let chunk = &src[pos + 9..pos + 9 + end];
            if let Some((_, buf)) = &mut capture {
                buf.push_str(chunk);
            }
            pos += 9 + end + 3;
        } else if src[pos..].starts_with("</") {
            pos += 2;
            let name_start = pos;
            if pos >= bytes.len() || !is_name_start(bytes[pos]) {
                return Err(malformed("invalid closing tag name"));
            }
            pos += 1;
            while pos < bytes.len() && is_name_char(bytes[pos]) {
                pos += 1;
            }
            let close_name = &src[name_start..pos];
            skip_ws(&mut pos);
            if pos >= bytes.len() || bytes[pos] != b'>' {
                return Err(malformed("unclosed closing tag"));
            }
            pos += 1;
            let Some(open_name) = stack.pop() else {
                return Err(malformed("unexpected closing tag"));
            };
            if open_name != close_name {
                return Err(malformed(&format!(
                    "mismatched closing tag </{close_name}> for <{open_name}>"
                )));
            }
            if stack.len() == 1
                && let Some((kind, value)) = capture.take()
            {
                match kind {
                    "etag" => {
                        if etag.is_none() {
                            etag = Some(value);
                        }
                    }
                    "code" => {
                        if error_code.is_none() {
                            error_code = Some(value);
                        }
                    }
                    _ => {}
                }
            }
        } else if src[pos..].starts_with("<?") || src[pos..].starts_with("<!") {
            return Err(malformed("unexpected directive inside XML body"));
        } else if bytes[pos] == b'<' {
            let (tag_name, self_closing) = parse_open_tag(&mut pos)?;
            let tag_local = local_name(tag_name);
            if capture.is_some() {
                return Err(malformed("unexpected nested element inside scalar value"));
            }
            if !is_error_root && tag_local == "Error" {
                return Err(malformed("unexpected <Error> element inside result"));
            }
            if !self_closing {
                stack.push(tag_name);
                if stack.len() == 2 {
                    if !is_error_root && tag_local == "ETag" {
                        capture = Some(("etag", String::new()));
                    } else if is_error_root && tag_local == "Code" {
                        capture = Some(("code", String::new()));
                    }
                }
            }
        } else {
            let Some(rel_next) = src[pos..].find('<') else {
                return Err(malformed("truncated XML text before closing tag"));
            };
            let text = &src[pos..pos + rel_next];
            if text.contains("]]>") {
                return Err(malformed("illegal ']]>' in character data"));
            }
            if let Some((_, buf)) = &mut capture {
                buf.push_str(&unescape(text));
            }
            pos += rel_next;
        }
    }

    // Only whitespace and comments may follow the closing root tag.
    loop {
        skip_ws(&mut pos);
        if src[pos..].starts_with("<!--") {
            let Some(end) = src[pos + 4..].find("-->") else {
                return Err(malformed("unclosed trailing XML comment"));
            };
            pos += 4 + end + 3;
        } else {
            break;
        }
    }
    if pos != bytes.len() {
        return Err(malformed("trailing content after closing root element"));
    }

    if is_error_root {
        let code = error_code.map(|v| v.trim().to_owned()).unwrap_or_default();
        eprintln!("storage backend {op} returned 200 Error: {code}");
        return Err(match code.as_str() {
            "AccessDenied" => Fault::forbidden(),
            "PreconditionFailed" => precondition_failed(),
            "NoSuchKey" | "NoSuchUpload" => not_found(),
            _ => unavailable(),
        });
    }

    etag.map(|value| value.trim().to_owned())
        .filter(|value| !value.is_empty())
        .ok_or_else(|| Fault::internal(format!("S3 {op} response omitted ETag")))
}

fn client() -> &'static reqwest::Client {
    static CLIENT: OnceLock<reqwest::Client> = OnceLock::new();
    CLIENT.get_or_init(|| {
        reqwest::Client::builder()
            .connect_timeout(Duration::from_secs(10))
            .read_timeout(Duration::from_secs(60))
            .redirect(reqwest::redirect::Policy::none())
            .build()
            .expect("storage HTTP client")
    })
}

fn encode(value: &str) -> String {
    utf8_percent_encode(value, UNRESERVED).to_string()
}

fn canonical_query(query: &[(&str, &str)]) -> String {
    let mut pairs: Vec<_> = query
        .iter()
        .map(|(key, value)| (encode(key), encode(value)))
        .collect();
    pairs.sort();
    pairs
        .iter()
        .map(|(key, value)| format!("{key}={value}"))
        .collect::<Vec<_>>()
        .join("&")
}

/// Signs a request with AWS Signature Version 4 for service `s3`. It adds
/// `host`, `x-amz-date`, `x-amz-content-sha256`, the session token if any,
/// and `authorization`, and signs every header the request carries. `url`
/// must already hold the SigV4 encoding of its path and query.
pub(crate) fn sign(
    method: &Method,
    url: &Url,
    headers: &mut HeaderMap,
    payload: &str,
    credentials: &Credentials,
    region: &str,
    now: OffsetDateTime,
) {
    let stamp = now
        .format(format_description!(
            "[year][month][day]T[hour][minute][second]Z"
        ))
        .expect("valid SigV4 time");
    let date = &stamp[..8];
    let host = match url.port() {
        Some(port) => format!("{}:{port}", url.host_str().unwrap_or_default()),
        None => url.host_str().unwrap_or_default().to_owned(),
    };
    let mut set = |name: &'static str, value: &str| {
        headers.insert(
            HeaderName::from_static(name),
            HeaderValue::from_str(value).expect("valid signed header"),
        );
    };
    set("host", &host);
    set("x-amz-date", &stamp);
    set("x-amz-content-sha256", payload);
    if let Some(token) = &credentials.session_token {
        set("x-amz-security-token", token);
    }
    let names: Vec<String> = {
        let mut names: Vec<_> = headers
            .keys()
            .map(|name| name.as_str().to_owned())
            .collect();
        names.sort();
        names.dedup();
        names
    };
    let canonical = canonical_request(
        method.as_str(),
        url.path(),
        url.query().unwrap_or_default(),
        &names
            .iter()
            .map(|name| {
                let values: Vec<_> = headers
                    .get_all(name.as_str())
                    .iter()
                    .map(|value| String::from_utf8_lossy(value.as_bytes()).into_owned())
                    .collect();
                (name.clone(), values.join(","))
            })
            .collect::<Vec<_>>(),
        payload,
    );
    let scope = format!("{date}/{region}/s3/aws4_request");
    let signature = signature(
        &credentials.secret_access_key,
        date,
        region,
        &string_to_sign(&stamp, &scope, &canonical),
    );
    let authorization = format!(
        "AWS4-HMAC-SHA256 Credential={}/{scope}, SignedHeaders={}, Signature={signature}",
        credentials.access_key_id,
        names.join(";")
    );
    let mut value = HeaderValue::from_str(&authorization).expect("valid authorization");
    value.set_sensitive(true);
    headers.insert(hyper::header::AUTHORIZATION, value);
}

/// The SigV4 canonical request. `headers` are lowercase names in sorted
/// order with their values; `path` and `query` are already encoded.
pub(crate) fn canonical_request(
    method: &str,
    path: &str,
    query: &str,
    headers: &[(String, String)],
    payload: &str,
) -> String {
    let mut canonical = format!("{method}\n{path}\n{query}\n");
    for (name, value) in headers {
        let value = value.split_whitespace().collect::<Vec<_>>().join(" ");
        canonical.push_str(&format!("{name}:{value}\n"));
    }
    let names: Vec<_> = headers.iter().map(|(name, _)| name.as_str()).collect();
    canonical.push_str(&format!("\n{}\n{payload}", names.join(";")));
    canonical
}

pub(crate) fn string_to_sign(stamp: &str, scope: &str, canonical: &str) -> String {
    format!(
        "AWS4-HMAC-SHA256\n{stamp}\n{scope}\n{}",
        hex(&Sha256::digest(canonical.as_bytes()))
    )
}

pub(crate) fn signature(secret: &str, date: &str, region: &str, string_to_sign: &str) -> String {
    use ring::hmac::{HMAC_SHA256, Key, sign};
    let step = |key: &[u8], data: &str| sign(&Key::new(HMAC_SHA256, key), data.as_bytes());
    let key = step(format!("AWS4{secret}").as_bytes(), date);
    let key = step(key.as_ref(), region);
    let key = step(key.as_ref(), "s3");
    let key = step(key.as_ref(), "aws4_request");
    hex(step(key.as_ref(), string_to_sign).as_ref())
}

/// Atomically reads an S3 object for zero-copy host streaming using
/// `If-Match` against the HEAD ETag, retrying if the object changes between
/// metadata inspection and the ranged or full GET.
pub(crate) async fn read_direct(
    selection: Selection<'_>,
    max_bytes: u64,
    request_headers: &HeaderMap,
) -> Result<crate::storage::DirectObjectRead, Fault> {
    let Selection {
        store,
        name,
        tenant,
        key,
        recursive,
        ..
    } = selection;
    if tenant.len() > 256
        || tenant.chars().any(char::is_control)
        || key.is_some_and(|key| !path_valid(key, recursive))
    {
        return Err(Fault::invalid());
    }
    let key = key.ok_or_else(Fault::invalid)?;
    let bucket = Bucket::from_config(store, &|name: &str| std::env::var_os(name))
        .map_err(Fault::internal)?;
    let partition = Partition::new(&bucket, name, tenant).map_err(Fault::internal)?;
    let object = partition.object(key);
    for _ in 0..3 {
        let headers = bucket.head(&object).await?.ok_or_else(not_found)?;
        let meta = partition.describe(key, &headers)?;
        let plan = crate::storage::evaluate_direct_read(&meta, max_bytes, request_headers)?;
        match plan {
            crate::storage::DirectReadPlan::NotModified
            | crate::storage::DirectReadPlan::RangeNotSatisfiable { .. } => {
                return Ok(crate::storage::DirectObjectRead {
                    meta,
                    plan,
                    body: None,
                });
            }
            crate::storage::DirectReadPlan::Full { total_size } => {
                if total_size == 0 {
                    return Ok(crate::storage::DirectObjectRead {
                        meta,
                        plan,
                        body: Some(crate::host::body(Bytes::new())),
                    });
                }
                let mut req_headers = HeaderMap::new();
                if let Some(etag) = headers.get("etag") {
                    req_headers.insert(hyper::header::IF_MATCH, etag.clone());
                }
                let url = bucket.url(Some(&object), &[]);
                let response = bucket
                    .send(Method::GET, url, req_headers, EMPTY_PAYLOAD, None)
                    .await?;
                match response.status() {
                    StatusCode::PRECONDITION_FAILED => continue,
                    StatusCode::OK => {
                        if let (Some(expected), Some(actual)) =
                            (headers.get("etag"), response.headers().get("etag"))
                            && expected != actual
                        {
                            continue;
                        }
                        return Ok(crate::storage::DirectObjectRead {
                            meta,
                            plan,
                            body: Some(stream(response)),
                        });
                    }
                    _ => return Err(failure(response).await),
                }
            }
            crate::storage::DirectReadPlan::Partial { start, end, .. } => {
                let mut req_headers = HeaderMap::new();
                let range = format!("bytes={start}-{end}");
                header(&mut req_headers, "range", &range);
                if let Some(etag) = headers.get("etag") {
                    req_headers.insert(hyper::header::IF_MATCH, etag.clone());
                }
                let url = bucket.url(Some(&object), &[]);
                let response = bucket
                    .send(Method::GET, url, req_headers, EMPTY_PAYLOAD, None)
                    .await?;
                match response.status() {
                    StatusCode::PRECONDITION_FAILED => continue,
                    StatusCode::PARTIAL_CONTENT => {
                        if let (Some(expected), Some(actual)) =
                            (headers.get("etag"), response.headers().get("etag"))
                            && expected != actual
                        {
                            continue;
                        }
                        return Ok(crate::storage::DirectObjectRead {
                            meta,
                            plan,
                            body: Some(stream(response)),
                        });
                    }
                    _ => return Err(failure(response).await),
                }
            }
        }
    }
    Err(Fault::new(
        409,
        "aborted",
        "storage object changed while it was read",
    ))
}

/// Serves one storage capability call for a store of kind `s3`.
pub(crate) async fn serve<B>(request: Request<B>, selection: Selection<'_>) -> Result<Reply, Fault>
where
    B: Body<Data = Bytes> + Unpin,
    B::Error: Display,
{
    let Selection {
        store,
        name,
        tenant,
        key,
        recursive,
        query,
        quota,
        quota_tracker,
        db,
        ..
    } = selection;
    if tenant.len() > 256
        || tenant.chars().any(char::is_control)
        || key.is_some_and(|key| !path_valid(key, recursive))
    {
        return Err(Fault::invalid());
    }
    let bucket = Bucket::from_config(store, &|name: &str| std::env::var_os(name))
        .map_err(Fault::internal)?;
    let partition = Partition::new(&bucket, name, tenant).map_err(Fault::internal)?;
    if matches!(*request.method(), Method::PUT | Method::DELETE) && store["access"] == "read_only" {
        return Err(Fault::forbidden());
    }
    let Some(key) = key else {
        return partition.list(query).await;
    };
    match *request.method() {
        Method::HEAD => {
            let headers = bucket
                .head(&partition.object(key))
                .await?
                .ok_or_else(not_found)?;
            object_reply(&partition.describe(key, &headers)?)
        }
        Method::GET => partition.read(key, query).await,
        Method::PUT => {
            partition
                .write(
                    request,
                    key,
                    store["max_object_bytes"].as_u64(),
                    quota,
                    quota_tracker,
                    db,
                )
                .await
        }
        Method::DELETE if recursive => {
            partition
                .delete_prefix(request.headers(), key, quota, quota_tracker, db)
                .await
        }
        Method::DELETE => {
            partition
                .delete(request.headers(), key, quota, quota_tracker, db)
                .await
        }
        _ => Err(Fault::invalid()),
    }
}

/// Commits a Host-staged upload into an S3 store, using server-side `CopyObject`
/// when already staged in the same bucket or streaming from the staged local
/// file / remote object otherwise, enforcing `max_object_bytes` and tenant quotas.
pub(crate) async fn commit_staged(
    selection: Selection<'_>,
    staged: &scenery_wire::StagedObjectRef,
    backend: &crate::storage::StagedBackend,
    opts: &crate::storage::CommitOptions,
) -> Result<(Reply, bool), Fault> {
    let Selection {
        store,
        name,
        tenant,
        key,
        quota,
        quota_tracker,
        db,
        ..
    } = selection;
    if tenant.len() > 256
        || tenant.chars().any(char::is_control)
        || key.is_none_or(|key| !path_valid(key, false))
    {
        return Err(Fault::invalid());
    }
    if store["access"] == "read_only" {
        return Err(Fault::forbidden());
    }
    let key = key.expect("validated key");
    let limit = store["max_object_bytes"].as_u64();
    if limit.is_some_and(|limit| limit > 0 && staged.size > limit) {
        return Err(Fault::new(
            413,
            "resource_exhausted",
            "storage object exceeds size limit",
        ));
    }
    let bucket = Bucket::from_config(store, &|name: &str| std::env::var_os(name))
        .map_err(Fault::internal)?;
    let partition = Partition::new(&bucket, name, tenant).map_err(Fault::internal)?;
    let media_type = opts
        .content_type
        .as_deref()
        .filter(|value| !value.is_empty())
        .or_else(|| (!staged.content_type.is_empty()).then_some(staged.content_type.as_str()))
        .map(str::to_owned)
        .unwrap_or_else(|| {
            mime_guess::from_path(key)
                .first_or_octet_stream()
                .to_string()
        });
    if media_type.len() > 255 {
        return Err(Fault::invalid());
    }
    let if_match = match &opts.if_match {
        Some(value) if !value.is_empty() => {
            Some(HeaderValue::from_str(value).map_err(|_| Fault::invalid())?)
        }
        _ => None,
    };
    if opts.if_none_match && if_match.is_some() {
        return Err(Fault::invalid());
    }

    let quota_key = partition.quota_key();
    let pg_pool = db.filter(|_| crate::plan::resolve_app_database_url().is_ok());
    let use_pg = pg_pool.is_some();
    let track_quota =
        quota.is_enabled() || quota_tracker.is_some_and(|tracker| tracker.has_partition(&quota_key));

    let mut pg_reservation: Option<PgQuotaReservationGuard> = None;
    let partition_lock = (!use_pg && track_quota)
        .then(|| quota_tracker.map(|tracker| tracker.partition_lock(&quota_key)))
        .flatten();
    let mut usage_guard = None;
    let mut next_local_usage: Option<crate::storage::TenantUsage> = None;

    if let Some(pool) = pg_pool {
        if quota.is_enabled() {
            pg_reservation = Some(
                partition
                    .pg_reserve_write(
                        quota_tracker,
                        pool,
                        &quota_key,
                        key,
                        if_match.as_ref(),
                        opts.if_none_match,
                        quota,
                        staged.size,
                    )
                    .await?,
            );
        } else if track_quota {
            partition
                .pg_mark_dirty(quota_tracker, pool, &quota_key)
                .await?;
        }
    } else {
        usage_guard = match &partition_lock {
            Some(lock) => Some(lock.lock().await),
            None => None,
        };
        next_local_usage = partition
            .prepare_write_quota_local(
                key,
                staged.size,
                if_match.as_ref(),
                opts.if_none_match,
                quota,
                usage_guard.as_deref_mut(),
            )
            .await?;
    }

    let mut headers = HeaderMap::new();
    header(&mut headers, "content-type", &media_type);
    header(&mut headers, SHA256_HEADER, &staged.sha256);
    if let Some(metadata) = &opts.metadata {
        let encoded = values::base64url(values::encode(metadata).as_bytes());
        header(&mut headers, METADATA_HEADER, &encoded);
    }
    if let Some(etag) = &if_match {
        headers.insert(hyper::header::IF_MATCH, etag.clone());
    }
    if opts.if_none_match {
        header(&mut headers, "if-none-match", "*");
    }

    // Invalidate local cached usage BEFORE executing any potentially-effective S3
    // mutation so errors, timeouts, or cancellations force an authoritative
    // rescan on the next check.
    if !use_pg
        && let Some(slot) = usage_guard.as_deref_mut()
    {
        *slot = None;
    }

    let dest = partition.object(key);
    let url = bucket.url(Some(&dest), &[]);
    let s3_result: Result<String, Fault> = async {
        match backend {
            crate::storage::StagedBackend::S3Object {
                bucket: src_bucket,
                object_key: src_key,
            } if bucket.same_bucket(src_bucket) => {
                let copy_source = src_bucket.copy_source_header(src_key);
                header(&mut headers, "x-amz-copy-source", &copy_source);
                header(&mut headers, "x-amz-metadata-directive", "REPLACE");
                let response = bucket
                    .send(Method::PUT, url, headers, EMPTY_PAYLOAD, None)
                    .await?;
                if !response.status().is_success() {
                    return Err(failure(response).await);
                }
                // Per AWS S3 API docs, CopyObject may return HTTP 200 with an XML
                // <Error> body. Strictly read and parse the XML body and require a
                // non-empty <ETag> before crediting quota or deleting the staged copy.
                let xml = read_text(response, 64 << 10).await?;
                parse_s3_200_etag(&xml, "CopyObject", "CopyObjectResult")
            }
            crate::storage::StagedBackend::LocalFile { path, .. } => {
                let file = tokio::fs::File::open(path)
                    .await
                    .map_err(|_| Fault::new(404, "not_found", "staged upload is unavailable"))?;
                header(&mut headers, "content-length", &staged.size.to_string());
                let body = reqwest::Body::wrap_stream(ReaderStream::new(file));
                let response = bucket
                    .send(Method::PUT, url, headers, &staged.sha256, Some(body))
                    .await?;
                if !response.status().is_success() {
                    return Err(failure(response).await);
                }
                Ok(response
                    .headers()
                    .get("etag")
                    .and_then(|value| value.to_str().ok())
                    .unwrap_or_default()
                    .to_owned())
            }
            crate::storage::StagedBackend::S3Object {
                bucket: src_bucket,
                object_key: src_key,
            } => {
                let stream = src_bucket.read_raw_stream(src_key).await?;
                header(&mut headers, "content-length", &staged.size.to_string());
                let body = reqwest::Body::wrap_stream(stream);
                let response = bucket
                    .send(Method::PUT, url, headers, &staged.sha256, Some(body))
                    .await?;
                if !response.status().is_success() {
                    return Err(failure(response).await);
                }
                Ok(response
                    .headers()
                    .get("etag")
                    .and_then(|value| value.to_str().ok())
                    .unwrap_or_default()
                    .to_owned())
            }
        }
    }
    .await;

    let etag = match s3_result {
        Ok(etag) => {
            if let Some(reservation) = pg_reservation.take() {
                reservation.settle_success().await;
            }
            etag
        }
        Err(err) => {
            if let Some(reservation) = pg_reservation.take() {
                reservation.release_dirty().await;
            }
            return Err(err);
        }
    };

    if !use_pg
        && let Some(updated) = next_local_usage
        && let Some(slot) = usage_guard.as_deref_mut()
    {
        *slot = Some(crate::storage::CachedTenantUsage {
            usage: updated,
            version: 0,
        });
    }
    let mut object = json!({
        "store": partition.name, "key": key, "size_bytes": staged.size, "content_type": media_type,
        "etag": etag, "sha256": staged.sha256, "modified_at": stamp(OffsetDateTime::now_utc()),
    });
    if !partition.tenant.is_empty() {
        object["tenant"] = json!(partition.tenant);
    }
    if let Some(metadata) = &opts.metadata {
        object["metadata"] = metadata.clone();
    }
    Ok((json_reply(StatusCode::CREATED, &object), false))
}

const PG_QUOTA_SCHEMA_SQL: &str = "
CREATE SCHEMA IF NOT EXISTS scenery;
CREATE TABLE IF NOT EXISTS scenery.scenery_storage_quota_usage (
    partition_key TEXT PRIMARY KEY,
    bytes BIGINT NOT NULL DEFAULT 0,
    objects BIGINT NOT NULL DEFAULT 0,
    dirty BOOLEAN NOT NULL DEFAULT TRUE,
    version BIGINT NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE scenery.scenery_storage_quota_usage
    ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS scenery.scenery_storage_quota_reservations (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    partition_key TEXT NOT NULL,
    store TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    object_key TEXT NOT NULL,
    reserved_bytes BIGINT NOT NULL,
    reserved_objects BIGINT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS scenery_storage_quota_reservations_partition_idx
    ON scenery.scenery_storage_quota_reservations (partition_key, store, tenant_id, expires_at);
CREATE INDEX IF NOT EXISTS scenery_storage_quota_reservations_key_idx
    ON scenery.scenery_storage_quota_reservations (partition_key, store, tenant_id, object_key, expires_at);
";

const PG_QUOTA_ENSURE_ROW_SQL: &str = "
INSERT INTO scenery.scenery_storage_quota_usage
    (partition_key, bytes, objects, dirty, version, updated_at)
VALUES ($1, 0, 0, TRUE, 0, now())
ON CONFLICT (partition_key) DO NOTHING;
";

const PG_QUOTA_LOCK_ROW_SQL: &str = "
SELECT bytes, objects, dirty, version
FROM scenery.scenery_storage_quota_usage
WHERE partition_key = $1
FOR UPDATE;
";

const PG_QUOTA_REAP_EXPIRED_SQL: &str = "
DELETE FROM scenery.scenery_storage_quota_reservations
WHERE partition_key = $1
  AND store = $2
  AND tenant_id = $3
  AND expires_at <= now()
RETURNING id::text;
";

const PG_QUOTA_MARK_DIRTY_EXISTING_SQL: &str = "
UPDATE scenery.scenery_storage_quota_usage
SET dirty = TRUE,
    version = version + 1,
    updated_at = now()
WHERE partition_key = $1;
";

const PG_QUOTA_ACTIVE_RESERVATIONS_SQL: &str = "
SELECT COALESCE(SUM(reserved_bytes), 0)::bigint,
       COALESCE(SUM(reserved_objects), 0)::bigint,
       COUNT(*)::bigint,
       COALESCE(BOOL_OR(object_key = $4), FALSE)
FROM scenery.scenery_storage_quota_reservations
WHERE partition_key = $1
  AND store = $2
  AND tenant_id = $3
  AND expires_at > now();
";

const PG_QUOTA_APPLY_SCAN_SQL: &str = "
UPDATE scenery.scenery_storage_quota_usage
SET bytes = $2,
    objects = $3,
    dirty = FALSE,
    version = version + 1,
    updated_at = now()
WHERE partition_key = $1
  AND version = $4
  AND NOT EXISTS (
      SELECT 1
      FROM scenery.scenery_storage_quota_reservations
      WHERE partition_key = $1
        AND store = $5
        AND tenant_id = $6
        AND expires_at > now()
  );
";

const PG_QUOTA_INSERT_RESERVATION_SQL: &str = "
INSERT INTO scenery.scenery_storage_quota_reservations
    (id, partition_key, store, tenant_id, object_key, reserved_bytes, reserved_objects, expires_at)
VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, now() + interval '5 minutes')
RETURNING id::text;
";

const PG_QUOTA_TOUCH_ON_RESERVE_SQL: &str = "
UPDATE scenery.scenery_storage_quota_usage
SET dirty = dirty OR $2,
    version = version + 1,
    updated_at = now()
WHERE partition_key = $1;
";

const PG_QUOTA_DELETE_RESERVATION_BY_ID_SQL: &str = "
DELETE FROM scenery.scenery_storage_quota_reservations
WHERE id = $1::text::uuid
RETURNING id::text;
";

const PG_QUOTA_SETTLE_SUCCESS_SQL: &str = "
UPDATE scenery.scenery_storage_quota_usage
SET bytes = GREATEST(0, bytes + $2),
    objects = GREATEST(0, objects + $3),
    dirty = dirty OR $4,
    version = version + 1,
    updated_at = now()
WHERE partition_key = $1;
";

const PG_QUOTA_MARK_DIRTY_SQL: &str = "
INSERT INTO scenery.scenery_storage_quota_usage
    (partition_key, bytes, objects, dirty, version, updated_at)
VALUES ($1, 0, 0, TRUE, 1, now())
ON CONFLICT (partition_key) DO UPDATE
SET dirty = TRUE,
    version = scenery.scenery_storage_quota_usage.version + 1,
    updated_at = now();
";

const PG_QUOTA_APPLY_DELETE_DELTA_SQL: &str = "
UPDATE scenery.scenery_storage_quota_usage
SET bytes = GREATEST(0, bytes - $2),
    objects = GREATEST(0, objects - $3),
    version = version + 1,
    updated_at = now()
WHERE partition_key = $1
  AND version = $4
  AND NOT dirty
  AND NOT EXISTS (
      SELECT 1
      FROM scenery.scenery_storage_quota_reservations
      WHERE partition_key = $1
        AND store = $5
        AND tenant_id = $6
        AND expires_at > now()
  );
";

const PG_QUOTA_MAX_RETRIES: usize = 8;
const PG_QUOTA_MAX_RESCANS: usize = 3;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct PgQuotaUsageRow {
    bytes: u64,
    objects: u64,
    dirty: bool,
    version: u64,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct QuotaReservationDelta {
    reserve_bytes: u64,
    reserve_objects: u64,
    settle_bytes_delta: i64,
    settle_objects_delta: i64,
}

/// Applies the state transition after reaping expired reservations: whenever
/// at least one abandoned reservation was reaped, marks the partition dirty and
/// bumps its monotonic version so the next check reconciles against S3.
fn apply_pg_reap_expired(row: PgQuotaUsageRow, reaped_count: usize) -> PgQuotaUsageRow {
    if reaped_count > 0 {
        PgQuotaUsageRow {
            dirty: true,
            version: row.version.saturating_add(1),
            ..row
        }
    } else {
        row
    }
}

/// Version-guarded application of an S3 `ListObjectsV2` rescan result.
/// Only overwrites `bytes`/`objects` and clears `dirty` if the partition
/// version has NOT advanced since the scan began AND no active reservations
/// exist; otherwise preserves newer settled writes and keeps `dirty = true`.
fn try_apply_pg_rescan(
    row: PgQuotaUsageRow,
    scan_start_version: u64,
    active_reservation_count: u64,
    scanned: crate::storage::TenantUsage,
) -> (PgQuotaUsageRow, bool) {
    if row.version == scan_start_version && active_reservation_count == 0 {
        (
            PgQuotaUsageRow {
                bytes: scanned.bytes,
                objects: scanned.objects,
                dirty: false,
                version: row.version.saturating_add(1),
            },
            true,
        )
    } else {
        (PgQuotaUsageRow { dirty: true, ..row }, false)
    }
}

/// Computes the quota check and reservation delta for a write against the
/// locked Postgres usage row and summed active reservations. Returns the delta
/// plus whether the partition must remain/become `dirty` on reservation.
#[allow(clippy::too_many_arguments)]
fn plan_pg_write_reservation(
    store: &str,
    tenant: &str,
    quota: crate::plan::StorageQuota,
    row: PgQuotaUsageRow,
    active_reserved_bytes: u64,
    active_reserved_objects: u64,
    scanned_fallback: Option<crate::storage::TenantUsage>,
    old_size: Option<u64>,
    new_size: u64,
    contested: bool,
) -> Result<(QuotaReservationDelta, bool), Fault> {
    let base = if row.dirty {
        let scanned = scanned_fallback.ok_or_else(unavailable)?;
        // When a scan could not be committed because of concurrent activity,
        // enforce quota conservatively against the larger of the row and scan
        // without clobbering newer settled counters in Postgres.
        crate::storage::TenantUsage {
            bytes: row.bytes.max(scanned.bytes),
            objects: row.objects.max(scanned.objects),
        }
    } else {
        crate::storage::TenantUsage {
            bytes: row.bytes,
            objects: row.objects,
        }
    };

    let effective_usage = crate::storage::TenantUsage {
        bytes: base.bytes.saturating_add(active_reserved_bytes),
        objects: base.objects.saturating_add(active_reserved_objects),
    };
    if quota.is_enabled() {
        crate::storage::QuotaTracker::check_write(
            store,
            tenant,
            quota,
            effective_usage,
            old_size,
            new_size,
        )?;
    }

    let delta = match old_size {
        Some(prev) => {
            let settle_bytes_delta = if new_size >= prev {
                i64::try_from(new_size - prev).unwrap_or(i64::MAX)
            } else {
                -(i64::try_from(prev - new_size).unwrap_or(i64::MAX))
            };
            QuotaReservationDelta {
                reserve_bytes: new_size.saturating_sub(prev),
                reserve_objects: 0,
                settle_bytes_delta,
                settle_objects_delta: 0,
            }
        }
        None => QuotaReservationDelta {
            reserve_bytes: new_size,
            reserve_objects: 1,
            settle_bytes_delta: i64::try_from(new_size).unwrap_or(i64::MAX),
            settle_objects_delta: 1,
        },
    };

    Ok((delta, row.dirty || contested))
}

#[cfg(test)]
fn apply_pg_settle_outcome(
    row: PgQuotaUsageRow,
    reservation_existed: bool,
    delta: QuotaReservationDelta,
    contested: bool,
) -> PgQuotaUsageRow {
    if !reservation_existed {
        // Reservation already expired and was reaped while S3 I/O stalled:
        // do not double-apply the delta; mark dirty so the next check rescans.
        return PgQuotaUsageRow {
            dirty: true,
            version: row.version.saturating_add(1),
            ..row
        };
    }
    let bytes = if delta.settle_bytes_delta >= 0 {
        row.bytes.saturating_add(delta.settle_bytes_delta as u64)
    } else {
        row.bytes
            .saturating_sub(delta.settle_bytes_delta.unsigned_abs())
    };
    let objects = if delta.settle_objects_delta >= 0 {
        row.objects
            .saturating_add(delta.settle_objects_delta as u64)
    } else {
        row.objects
            .saturating_sub(delta.settle_objects_delta.unsigned_abs())
    };
    PgQuotaUsageRow {
        bytes,
        objects,
        dirty: row.dirty || contested,
        version: row.version.saturating_add(1),
    }
}

#[cfg(test)]
fn apply_pg_release_dirty_row(row: PgQuotaUsageRow) -> PgQuotaUsageRow {
    PgQuotaUsageRow {
        dirty: true,
        version: row.version.saturating_add(1),
        ..row
    }
}

async fn pg_mark_partition_dirty(pool: &crate::database::Pool, quota_key: &str) -> Result<(), Fault> {
    let mut conn = pool.acquire().await.map_err(|_| unavailable())?;
    let tx = conn.transaction().await.map_err(|_| unavailable())?;
    tx.execute(PG_QUOTA_MARK_DIRTY_SQL, &[&quota_key])
        .await
        .map_err(|_| unavailable())?;
    tx.commit().await.map_err(|_| unavailable())?;
    Ok(())
}

async fn pg_release_reservation_dirty(
    pool: crate::database::Pool,
    quota_key: String,
    reservation_id: String,
) -> bool {
    let Ok(mut conn) = pool.acquire().await else {
        return false;
    };
    let Ok(tx) = conn.transaction().await else {
        return false;
    };
    if tx
        .execute(PG_QUOTA_ENSURE_ROW_SQL, &[&quota_key])
        .await
        .is_err()
    {
        return false;
    }
    if tx
        .query_one(PG_QUOTA_LOCK_ROW_SQL, &[&quota_key])
        .await
        .is_err()
    {
        return false;
    }
    if tx
        .query(PG_QUOTA_DELETE_RESERVATION_BY_ID_SQL, &[&reservation_id])
        .await
        .is_err()
    {
        return false;
    }
    if tx
        .execute(PG_QUOTA_MARK_DIRTY_EXISTING_SQL, &[&quota_key])
        .await
        .is_err()
    {
        return false;
    }
    tx.commit().await.is_ok()
}

/// RAII guard for an explicit per-mutation Postgres S3 quota reservation row.
/// On verified S3 success, `settle_success` deletes the reservation by `id` and
/// applies its delta (or marks `dirty = TRUE` if the reservation had already
/// expired/been reaped or the object key was contested). On error or
/// cancellation (future drop), deletes the reservation by `id` and marks the
/// partition `dirty = TRUE` with an incremented version.
struct PgQuotaReservationGuard {
    pool: crate::database::Pool,
    quota_key: String,
    reservation_id: String,
    delta: QuotaReservationDelta,
    contested: bool,
    settled: bool,
}

impl PgQuotaReservationGuard {
    async fn settle_success(mut self) {
        let Ok(mut conn) = self.pool.acquire().await else {
            return;
        };
        let Ok(tx) = conn.transaction().await else {
            return;
        };
        if tx
            .execute(PG_QUOTA_ENSURE_ROW_SQL, &[&self.quota_key])
            .await
            .is_err()
        {
            return;
        }
        if tx
            .query_one(PG_QUOTA_LOCK_ROW_SQL, &[&self.quota_key])
            .await
            .is_err()
        {
            return;
        }
        let Ok(deleted) = tx
            .query(PG_QUOTA_DELETE_RESERVATION_BY_ID_SQL, &[&self.reservation_id])
            .await
        else {
            return;
        };
        let update_ok = if !deleted.is_empty() {
            tx.execute(
                PG_QUOTA_SETTLE_SUCCESS_SQL,
                &[
                    &self.quota_key,
                    &self.delta.settle_bytes_delta,
                    &self.delta.settle_objects_delta,
                    &self.contested,
                ],
            )
            .await
            .is_ok()
        } else {
            // Reservation expired and was reaped before settlement; force a
            // fresh rescan instead of applying a potentially stale delta.
            tx.execute(PG_QUOTA_MARK_DIRTY_EXISTING_SQL, &[&self.quota_key])
                .await
                .is_ok()
        };
        if update_ok && tx.commit().await.is_ok() {
            self.settled = true;
        }
    }

    async fn release_dirty(mut self) {
        if pg_release_reservation_dirty(
            self.pool.clone(),
            self.quota_key.clone(),
            self.reservation_id.clone(),
        )
        .await
        {
            self.settled = true;
        }
    }
}

impl Drop for PgQuotaReservationGuard {
    fn drop(&mut self) {
        if !self.settled
            && let Ok(handle) = tokio::runtime::Handle::try_current()
        {
            let pool = self.pool.clone();
            let quota_key = self.quota_key.clone();
            let reservation_id = self.reservation_id.clone();
            handle.spawn(async move {
                let _ = pg_release_reservation_dirty(pool, quota_key, reservation_id).await;
            });
        }
    }
}

/// RAII guard for Postgres-coordinated S3 delete operations. Marks the shared
/// partition `dirty = TRUE` if the delete fails, partially fails, or is dropped
/// mid-flight before the relative delete delta commits.
struct PgDirtyOnDropGuard {
    pool: crate::database::Pool,
    quota_key: String,
    armed: bool,
}

impl PgDirtyOnDropGuard {
    fn new(pool: crate::database::Pool, quota_key: String) -> Self {
        Self {
            pool,
            quota_key,
            armed: true,
        }
    }

    fn disarm(mut self) {
        self.armed = false;
    }

    async fn mark_dirty_now(mut self) {
        if pg_mark_partition_dirty(&self.pool, &self.quota_key)
            .await
            .is_ok()
        {
            self.armed = false;
        }
    }
}

impl Drop for PgDirtyOnDropGuard {
    fn drop(&mut self) {
        if self.armed
            && let Ok(handle) = tokio::runtime::Handle::try_current()
        {
            let pool = self.pool.clone();
            let quota_key = self.quota_key.clone();
            handle.spawn(async move {
                let _ = pg_mark_partition_dirty(&pool, &quota_key).await;
            });
        }
    }
}

/// The objects of one store and tenant.
struct Partition<'a> {
    bucket: &'a Bucket,
    name: &'a str,
    tenant: &'a str,
    root: String,
}

impl<'a> Partition<'a> {
    fn new(bucket: &'a Bucket, name: &'a str, tenant: &'a str) -> Result<Self> {
        ensure!(
            !name.is_empty() && path_valid(name, false) && !name.contains('/'),
            "storage store name is invalid"
        );
        let scope = if tenant.is_empty() {
            "shared".to_owned()
        } else {
            format!("tenants/{}", URL_SAFE_NO_PAD.encode(tenant))
        };
        Ok(Self {
            bucket,
            name,
            tenant,
            root: format!("{}{name}/{scope}/", bucket.prefix),
        })
    }

    fn object(&self, key: &str) -> String {
        format!("{}{key}", self.root)
    }

    fn quota_key(&self) -> String {
        format!(
            "s3:{}:{}:{}:{}",
            self.bucket.endpoint, self.bucket.bucket, self.name, self.root
        )
    }

    async fn scan_usage(&self) -> Result<crate::storage::TenantUsage, Fault> {
        let mut usage = crate::storage::TenantUsage::default();
        let mut token: Option<String> = None;
        loop {
            let mut parameters = vec![
                ("list-type", "2"),
                ("prefix", self.root.as_str()),
                ("max-keys", "1000"),
            ];
            if let Some(current) = token.as_deref() {
                parameters.push(("continuation-token", current));
            }
            let url = self.bucket.url(None, &parameters);
            let response = self
                .bucket
                .send(Method::GET, url, HeaderMap::new(), EMPTY_PAYLOAD, None)
                .await?;
            if !response.status().is_success() {
                return Err(failure(response).await);
            }
            let document = read_text(response, LIST_LIMIT).await?;
            for entry in elements(&document, "Contents") {
                let Some(key) = element(entry, "Key").map(unescape) else {
                    continue;
                };
                if key.strip_prefix(&self.root).is_none() {
                    continue;
                }
                let size = element(entry, "Size")
                    .and_then(|value| value.parse::<u64>().ok())
                    .unwrap_or(0);
                usage.objects = usage.objects.saturating_add(1);
                usage.bytes = usage.bytes.saturating_add(size);
            }
            if element(&document, "IsTruncated") == Some("true")
                && let Some(next) = element(&document, "NextContinuationToken").map(unescape)
            {
                token = Some(next);
            } else {
                break;
            }
        }
        Ok(usage)
    }

    async fn pg_ensure_schema(
        quota_tracker: Option<&crate::storage::QuotaTracker>,
        db: &crate::database::Pool,
    ) -> Result<(), Fault> {
        let init = async {
            let conn = db.acquire().await.map_err(|_| unavailable())?;
            conn.batch_execute(PG_QUOTA_SCHEMA_SQL)
                .await
                .map_err(|_| unavailable())?;
            Ok::<(), Fault>(())
        };
        if let Some(tracker) = quota_tracker {
            tracker
                .pg_quota_schema()
                .get_or_try_init(|| init)
                .await
                .map(|_| ())
        } else {
            init.await
        }
    }

    async fn pg_mark_dirty(
        &self,
        quota_tracker: Option<&crate::storage::QuotaTracker>,
        pool: &crate::database::Pool,
        quota_key: &str,
    ) -> Result<(), Fault> {
        Self::pg_ensure_schema(quota_tracker, pool).await?;
        pg_mark_partition_dirty(pool, quota_key).await
    }

    async fn pg_snapshot_version(
        &self,
        quota_tracker: Option<&crate::storage::QuotaTracker>,
        pool: &crate::database::Pool,
        quota_key: &str,
    ) -> Result<u64, Fault> {
        Self::pg_ensure_schema(quota_tracker, pool).await?;
        let mut conn = pool.acquire().await.map_err(|_| unavailable())?;
        let tx = conn.transaction().await.map_err(|_| unavailable())?;
        tx.execute(PG_QUOTA_ENSURE_ROW_SQL, &[&quota_key])
            .await
            .map_err(|_| unavailable())?;
        let row = tx
            .query_one(PG_QUOTA_LOCK_ROW_SQL, &[&quota_key])
            .await
            .map_err(|_| unavailable())?;
        let mut state = PgQuotaUsageRow {
            bytes: row.get::<_, i64>(0).max(0) as u64,
            objects: row.get::<_, i64>(1).max(0) as u64,
            dirty: row.get(2),
            version: row.get::<_, i64>(3).max(0) as u64,
        };
        let reaped = tx
            .query(
                PG_QUOTA_REAP_EXPIRED_SQL,
                &[&quota_key, &self.name, &self.tenant],
            )
            .await
            .map_err(|_| unavailable())?;
        if !reaped.is_empty() {
            state = apply_pg_reap_expired(state, reaped.len());
            tx.execute(PG_QUOTA_MARK_DIRTY_EXISTING_SQL, &[&quota_key])
                .await
                .map_err(|_| unavailable())?;
        }
        tx.commit().await.map_err(|_| unavailable())?;
        Ok(state.version)
    }

    async fn pg_apply_prefix_delete_delta(
        &self,
        quota_tracker: Option<&crate::storage::QuotaTracker>,
        pool: &crate::database::Pool,
        quota_key: &str,
        start_version: u64,
        deleted_bytes: u64,
        deleted_objects: u64,
    ) -> Result<(), Fault> {
        Self::pg_ensure_schema(quota_tracker, pool).await?;
        let mut conn = pool.acquire().await.map_err(|_| unavailable())?;
        let tx = conn.transaction().await.map_err(|_| unavailable())?;
        tx.execute(PG_QUOTA_ENSURE_ROW_SQL, &[&quota_key])
            .await
            .map_err(|_| unavailable())?;
        let _ = tx
            .query_one(PG_QUOTA_LOCK_ROW_SQL, &[&quota_key])
            .await
            .map_err(|_| unavailable())?;
        let reaped = tx
            .query(
                PG_QUOTA_REAP_EXPIRED_SQL,
                &[&quota_key, &self.name, &self.tenant],
            )
            .await
            .map_err(|_| unavailable())?;
        if !reaped.is_empty() {
            tx.execute(PG_QUOTA_MARK_DIRTY_EXISTING_SQL, &[&quota_key])
                .await
                .map_err(|_| unavailable())?;
            tx.commit().await.map_err(|_| unavailable())?;
            return Ok(());
        }
        let d_bytes = i64::try_from(deleted_bytes).unwrap_or(i64::MAX);
        let d_objects = i64::try_from(deleted_objects).unwrap_or(i64::MAX);
        let expected_version = i64::try_from(start_version).unwrap_or(i64::MAX);
        let updated = tx
            .execute(
                PG_QUOTA_APPLY_DELETE_DELTA_SQL,
                &[
                    &quota_key,
                    &d_bytes,
                    &d_objects,
                    &expected_version,
                    &self.name,
                    &self.tenant,
                ],
            )
            .await
            .map_err(|_| unavailable())?;
        if updated == 0 {
            tx.execute(PG_QUOTA_MARK_DIRTY_EXISTING_SQL, &[&quota_key])
                .await
                .map_err(|_| unavailable())?;
        }
        tx.commit().await.map_err(|_| unavailable())?;
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    async fn pg_reserve_write(
        &self,
        quota_tracker: Option<&crate::storage::QuotaTracker>,
        pool: &crate::database::Pool,
        quota_key: &str,
        key: &str,
        if_match: Option<&HeaderValue>,
        absent: bool,
        quota: crate::plan::StorageQuota,
        new_size: u64,
    ) -> Result<PgQuotaReservationGuard, Fault> {
        Self::pg_ensure_schema(quota_tracker, pool).await?;
        let mut scanned: Option<(u64, crate::storage::TenantUsage)> = None;
        let mut rescan_attempts = 0usize;
        let mut cached_head: Option<(u64, Option<u64>)> = None;
        let mut contention_attempts = 0usize;

        loop {
            let mut conn = pool.acquire().await.map_err(|_| unavailable())?;
            let tx = conn.transaction().await.map_err(|_| unavailable())?;
            tx.execute(PG_QUOTA_ENSURE_ROW_SQL, &[&quota_key])
                .await
                .map_err(|_| unavailable())?;
            let row = tx
                .query_one(PG_QUOTA_LOCK_ROW_SQL, &[&quota_key])
                .await
                .map_err(|_| unavailable())?;
            let mut state = PgQuotaUsageRow {
                bytes: row.get::<_, i64>(0).max(0) as u64,
                objects: row.get::<_, i64>(1).max(0) as u64,
                dirty: row.get(2),
                version: row.get::<_, i64>(3).max(0) as u64,
            };

            // Reap expired reservations first; any reaped reservation marks the
            // partition dirty and increments version so S3 truth is reconciled.
            let reaped = tx
                .query(
                    PG_QUOTA_REAP_EXPIRED_SQL,
                    &[&quota_key, &self.name, &self.tenant],
                )
                .await
                .map_err(|_| unavailable())?;
            if !reaped.is_empty() {
                state = apply_pg_reap_expired(state, reaped.len());
                tx.execute(PG_QUOTA_MARK_DIRTY_EXISTING_SQL, &[&quota_key])
                    .await
                    .map_err(|_| unavailable())?;
            }

            let active_row = tx
                .query_one(
                    PG_QUOTA_ACTIVE_RESERVATIONS_SQL,
                    &[&quota_key, &self.name, &self.tenant, &key],
                )
                .await
                .map_err(|_| unavailable())?;
            let active_reserved_bytes = active_row.get::<_, i64>(0).max(0) as u64;
            let active_reserved_objects = active_row.get::<_, i64>(1).max(0) as u64;
            let active_count = active_row.get::<_, i64>(2).max(0) as u64;
            let key_active: bool = active_row.get(3);

            // Version-guarded application of a completed S3 rescan: only apply
            // if version matches scan_start_version AND no active reservations exist.
            let mut scanned_fallback = None;
            if let Some((scan_start_version, scanned_usage)) = scanned {
                if state.dirty {
                    let (next_state, applied) = try_apply_pg_rescan(
                        state,
                        scan_start_version,
                        active_count,
                        scanned_usage,
                    );
                    if applied {
                        let b = i64::try_from(next_state.bytes).unwrap_or(i64::MAX);
                        let o = i64::try_from(next_state.objects).unwrap_or(i64::MAX);
                        let expected_v = i64::try_from(scan_start_version).unwrap_or(i64::MAX);
                        let updated = tx
                            .execute(
                                PG_QUOTA_APPLY_SCAN_SQL,
                                &[&quota_key, &b, &o, &expected_v, &self.name, &self.tenant],
                            )
                            .await
                            .map_err(|_| unavailable())?;
                        if updated > 0 {
                            state = next_state;
                            scanned = None;
                        } else {
                            scanned_fallback = Some(scanned_usage);
                        }
                    } else {
                        scanned_fallback = Some(scanned_usage);
                    }
                } else {
                    scanned = None;
                }
            }

            if state.dirty
                && (scanned.is_none()
                    || (active_count == 0 && rescan_attempts < PG_QUOTA_MAX_RESCANS))
                && rescan_attempts < PG_QUOTA_MAX_RESCANS
            {
                let scan_start_version = state.version;
                tx.commit().await.map_err(|_| unavailable())?;
                drop(conn);
                rescan_attempts += 1;
                let usage = self.scan_usage().await?;
                scanned = Some((scan_start_version, usage));
                continue;
            }

            // Serialize concurrent mutations targeting the same object_key so
            // overlapping overwrites/deletes cannot double-subtract old sizes.
            if key_active && contention_attempts < PG_QUOTA_MAX_RETRIES {
                tx.commit().await.map_err(|_| unavailable())?;
                drop(conn);
                cached_head = None;
                contention_attempts += 1;
                tokio::time::sleep(Duration::from_millis(15 * contention_attempts as u64)).await;
                continue;
            }

            let old_size = match cached_head {
                Some((head_version, size)) if head_version == state.version => size,
                Some((_, size)) if contention_attempts >= PG_QUOTA_MAX_RETRIES => size,
                _ => {
                    let head_version = state.version;
                    tx.commit().await.map_err(|_| unavailable())?;
                    drop(conn);
                    if cached_head.is_some() {
                        contention_attempts += 1;
                    }
                    let size = self
                        .check_write_preconditions(key, if_match, absent)
                        .await?;
                    cached_head = Some((head_version, size));
                    continue;
                }
            };

            let head_stale = cached_head.is_some_and(|(v, _)| v != state.version);
            let contested = key_active || head_stale;

            let (delta, mark_dirty) = plan_pg_write_reservation(
                self.name,
                self.tenant,
                quota,
                state,
                active_reserved_bytes,
                active_reserved_objects,
                scanned_fallback,
                old_size,
                new_size,
                contested,
            )?;

            let reserve_bytes = i64::try_from(delta.reserve_bytes).unwrap_or(i64::MAX);
            let reserve_objects = i64::try_from(delta.reserve_objects).unwrap_or(i64::MAX);
            let reservation_id: String = tx
                .query_one(
                    PG_QUOTA_INSERT_RESERVATION_SQL,
                    &[
                        &quota_key,
                        &self.name,
                        &self.tenant,
                        &key,
                        &reserve_bytes,
                        &reserve_objects,
                    ],
                )
                .await
                .map_err(|_| unavailable())?
                .get(0);
            tx.execute(PG_QUOTA_TOUCH_ON_RESERVE_SQL, &[&quota_key, &mark_dirty])
                .await
                .map_err(|_| unavailable())?;
            tx.commit().await.map_err(|_| unavailable())?;

            return Ok(PgQuotaReservationGuard {
                pool: pool.clone(),
                quota_key: quota_key.to_owned(),
                reservation_id,
                delta,
                contested,
                settled: false,
            });
        }
    }

    async fn pg_reserve_delete(
        &self,
        quota_tracker: Option<&crate::storage::QuotaTracker>,
        pool: &crate::database::Pool,
        quota_key: &str,
        key: &str,
        if_match: Option<&HeaderValue>,
        absent: bool,
    ) -> Result<Option<PgQuotaReservationGuard>, Fault> {
        Self::pg_ensure_schema(quota_tracker, pool).await?;
        let object = self.object(key);
        let mut cached_head: Option<(u64, Option<u64>)> = None;
        let mut contention_attempts = 0usize;

        loop {
            let mut conn = pool.acquire().await.map_err(|_| unavailable())?;
            let tx = conn.transaction().await.map_err(|_| unavailable())?;
            tx.execute(PG_QUOTA_ENSURE_ROW_SQL, &[&quota_key])
                .await
                .map_err(|_| unavailable())?;
            let row = tx
                .query_one(PG_QUOTA_LOCK_ROW_SQL, &[&quota_key])
                .await
                .map_err(|_| unavailable())?;
            let mut state = PgQuotaUsageRow {
                bytes: row.get::<_, i64>(0).max(0) as u64,
                objects: row.get::<_, i64>(1).max(0) as u64,
                dirty: row.get(2),
                version: row.get::<_, i64>(3).max(0) as u64,
            };

            let reaped = tx
                .query(
                    PG_QUOTA_REAP_EXPIRED_SQL,
                    &[&quota_key, &self.name, &self.tenant],
                )
                .await
                .map_err(|_| unavailable())?;
            if !reaped.is_empty() {
                state = apply_pg_reap_expired(state, reaped.len());
                tx.execute(PG_QUOTA_MARK_DIRTY_EXISTING_SQL, &[&quota_key])
                    .await
                    .map_err(|_| unavailable())?;
            }

            let active_row = tx
                .query_one(
                    PG_QUOTA_ACTIVE_RESERVATIONS_SQL,
                    &[&quota_key, &self.name, &self.tenant, &key],
                )
                .await
                .map_err(|_| unavailable())?;
            let key_active: bool = active_row.get(3);

            if key_active && contention_attempts < PG_QUOTA_MAX_RETRIES {
                tx.commit().await.map_err(|_| unavailable())?;
                drop(conn);
                cached_head = None;
                contention_attempts += 1;
                tokio::time::sleep(Duration::from_millis(15 * contention_attempts as u64)).await;
                continue;
            }

            let deleted_size = match cached_head {
                Some((head_version, size)) if head_version == state.version => size,
                Some((_, size)) if contention_attempts >= PG_QUOTA_MAX_RETRIES => size,
                _ => {
                    let head_version = state.version;
                    tx.commit().await.map_err(|_| unavailable())?;
                    drop(conn);
                    if cached_head.is_some() {
                        contention_attempts += 1;
                    }
                    let current = self.bucket.head(&object).await?;
                    if if_match.is_some() || absent {
                        let matches = match (&current, if_match) {
                            (Some(_), None) => false,
                            (None, None) => true,
                            (Some(headers), Some(expected)) => headers.get("etag") == Some(expected),
                            (None, Some(_)) => false,
                        };
                        if !matches {
                            return Err(precondition_failed());
                        }
                    }
                    if current.is_none() {
                        return Ok(None);
                    }
                    let size = current.as_ref().and_then(|headers| {
                        headers
                            .get("content-length")
                            .and_then(|value| value.to_str().ok())
                            .and_then(|value| value.parse::<u64>().ok())
                    });
                    cached_head = Some((head_version, size));
                    continue;
                }
            };

            let head_stale = cached_head.is_some_and(|(v, _)| v != state.version);
            let contested = key_active || head_stale || deleted_size.is_none();
            let delta = match deleted_size {
                Some(prev) => QuotaReservationDelta {
                    reserve_bytes: 0,
                    reserve_objects: 0,
                    settle_bytes_delta: -(i64::try_from(prev).unwrap_or(i64::MAX)),
                    settle_objects_delta: -1,
                },
                None => QuotaReservationDelta {
                    reserve_bytes: 0,
                    reserve_objects: 0,
                    settle_bytes_delta: 0,
                    settle_objects_delta: 0,
                },
            };

            let zero = 0i64;
            let reservation_id: String = tx
                .query_one(
                    PG_QUOTA_INSERT_RESERVATION_SQL,
                    &[&quota_key, &self.name, &self.tenant, &key, &zero, &zero],
                )
                .await
                .map_err(|_| unavailable())?
                .get(0);
            let mark_dirty = state.dirty || contested;
            tx.execute(PG_QUOTA_TOUCH_ON_RESERVE_SQL, &[&quota_key, &mark_dirty])
                .await
                .map_err(|_| unavailable())?;
            tx.commit().await.map_err(|_| unavailable())?;

            return Ok(Some(PgQuotaReservationGuard {
                pool: pool.clone(),
                quota_key: quota_key.to_owned(),
                reservation_id,
                delta,
                contested,
                settled: false,
            }));
        }
    }

    async fn check_write_preconditions(
        &self,
        key: &str,
        if_match: Option<&HeaderValue>,
        absent: bool,
    ) -> Result<Option<u64>, Fault> {
        let existing = self.bucket.head(&self.object(key)).await?;
        if absent && existing.is_some() {
            return Err(precondition_failed());
        }
        if let Some(expected) = if_match
            && existing.as_ref().and_then(|h| h.get("etag")) != Some(expected)
        {
            return Err(precondition_failed());
        }
        Ok(existing.as_ref().and_then(|headers| {
            headers
                .get("content-length")
                .and_then(|value| value.to_str().ok())
                .and_then(|value| value.parse::<u64>().ok())
        }))
    }

    async fn prepare_write_quota_local(
        &self,
        key: &str,
        new_size: u64,
        if_match: Option<&HeaderValue>,
        absent: bool,
        quota: crate::plan::StorageQuota,
        usage_slot: Option<&mut Option<crate::storage::CachedTenantUsage>>,
    ) -> Result<Option<crate::storage::TenantUsage>, Fault> {
        let cached = usage_slot.as_deref().copied().flatten().map(|c| c.usage);
        if !quota.is_enabled() && cached.is_none() {
            return Ok(None);
        }
        let base_usage = match cached {
            Some(usage) => usage,
            None => {
                let scanned = self.scan_usage().await?;
                if let Some(slot) = usage_slot {
                    *slot = Some(crate::storage::CachedTenantUsage {
                        usage: scanned,
                        version: 0,
                    });
                }
                scanned
            }
        };
        let old_size = self
            .check_write_preconditions(key, if_match, absent)
            .await?;
        if quota.is_enabled() {
            Ok(Some(crate::storage::QuotaTracker::check_write(
                self.name,
                self.tenant,
                quota,
                base_usage,
                old_size,
                new_size,
            )?))
        } else {
            Ok(Some(crate::storage::QuotaTracker::apply_write(
                base_usage, old_size, new_size,
            )))
        }
    }

    /// The Worker ABI object record of `key` from its response headers.
    fn describe(&self, key: &str, headers: &HeaderMap) -> Result<Value, Fault> {
        let text = |name: &str| headers.get(name).and_then(|value| value.to_str().ok());
        let size: u64 = text("content-length")
            .and_then(|value| value.parse().ok())
            .ok_or_else(|| Fault::internal("storage backend omitted the object size"))?;
        let mut object = json!({
            "store": self.name, "key": key, "size_bytes": size,
            "content_type": text("content-type").unwrap_or("application/octet-stream"),
            "etag": text("etag").unwrap_or_default(),
            "sha256": text(SHA256_HEADER).unwrap_or_default(),
            "modified_at": text("last-modified")
                .and_then(|value| httpdate::parse_http_date(value).ok())
                .map_or_else(|| stamp(OffsetDateTime::now_utc()), |at| stamp(at.into())),
        });
        if !self.tenant.is_empty() {
            object["tenant"] = json!(self.tenant);
        }
        if let Some(encoded) = text(METADATA_HEADER) {
            let metadata = URL_SAFE_NO_PAD
                .decode(encoded)
                .ok()
                .and_then(|raw| values::parse(&raw).ok())
                .filter(Value::is_object)
                .ok_or_else(|| Fault::internal("storage object metadata is malformed"))?;
            object["metadata"] = metadata;
        }
        Ok(object)
    }

    async fn read(&self, key: &str, query: &BTreeMap<String, Vec<String>>) -> Result<Reply, Fault> {
        let object = self.object(key);
        let offset = get_usize(query, "offset")?;
        let length = get_usize(query, "length")?;
        if offset.is_none() && length.is_none() {
            let url = self.bucket.url(Some(&object), &[]);
            let response = self
                .bucket
                .send(Method::GET, url, HeaderMap::new(), EMPTY_PAYLOAD, None)
                .await?;
            if !response.status().is_success() {
                return Err(failure(response).await);
            }
            let mut reply = object_reply(&self.describe(key, response.headers())?)?;
            *reply.body_mut() = stream(response);
            return Ok(reply);
        }
        let (offset, length) = (offset.unwrap_or(0), length.unwrap_or(u64::MAX));
        // The range is read from the version the metadata describes; a
        // write in between is retried against the new version.
        for _ in 0..3 {
            let headers = self.bucket.head(&object).await?.ok_or_else(not_found)?;
            let described = self.describe(key, &headers)?;
            let size = described["size_bytes"].as_u64().unwrap_or_default();
            if offset > size {
                return Err(Fault::invalid());
            }
            let length = (size - offset).min(length);
            let mut reply = object_reply(&described)?;
            header(reply.headers_mut(), "content-length", &length.to_string());
            if length == 0 {
                return Ok(reply);
            }
            let mut request = HeaderMap::new();
            let range = format!("bytes={offset}-{}", offset + length - 1);
            header(&mut request, "range", &range);
            if let Some(etag) = headers.get("etag") {
                request.insert(hyper::header::IF_MATCH, etag.clone());
            }
            let url = self.bucket.url(Some(&object), &[]);
            let response = self
                .bucket
                .send(Method::GET, url, request, EMPTY_PAYLOAD, None)
                .await?;
            match response.status() {
                StatusCode::PRECONDITION_FAILED => continue,
                StatusCode::PARTIAL_CONTENT => {
                    *reply.body_mut() = stream(response);
                    return Ok(reply);
                }
                _ => return Err(failure(response).await),
            }
        }
        Err(Fault::new(
            409,
            "aborted",
            "storage object changed while it was read",
        ))
    }

    async fn write<B>(
        &self,
        request: Request<B>,
        key: &str,
        limit: Option<u64>,
        quota: crate::plan::StorageQuota,
        quota_tracker: Option<&crate::storage::QuotaTracker>,
        db: Option<&crate::database::Pool>,
    ) -> Result<Reply, Fault>
    where
        B: Body<Data = Bytes> + Unpin,
        B::Error: Display,
    {
        let (parts, body) = request.into_parts();
        let (if_match, absent) = preconditions(&parts.headers)?;
        let media_type = parts
            .headers
            .get("content-type")
            .and_then(|value| value.to_str().ok())
            .map(str::to_owned)
            .unwrap_or_else(|| {
                mime_guess::from_path(key)
                    .first_or_octet_stream()
                    .to_string()
            });
        if media_type.len() > 255 {
            return Err(Fault::invalid());
        }
        let metadata = user_metadata(&parts.headers)?;
        let (file, size, digest) = spool(body, limit).await?;
        let quota_key = self.quota_key();
        let pg_pool = db.filter(|_| crate::plan::resolve_app_database_url().is_ok());
        let use_pg = pg_pool.is_some();
        let track_quota = quota.is_enabled()
            || quota_tracker.is_some_and(|tracker| tracker.has_partition(&quota_key));

        let mut pg_reservation: Option<PgQuotaReservationGuard> = None;
        let partition_lock = (!use_pg && track_quota)
            .then(|| quota_tracker.map(|tracker| tracker.partition_lock(&quota_key)))
            .flatten();
        let mut usage_guard = None;
        let mut next_local_usage: Option<crate::storage::TenantUsage> = None;

        if let Some(pool) = pg_pool {
            if quota.is_enabled() {
                pg_reservation = Some(
                    self.pg_reserve_write(
                        quota_tracker,
                        pool,
                        &quota_key,
                        key,
                        if_match.as_ref(),
                        absent,
                        quota,
                        size,
                    )
                    .await?,
                );
            } else if track_quota {
                self.pg_mark_dirty(quota_tracker, pool, &quota_key).await?;
            }
        } else {
            usage_guard = match &partition_lock {
                Some(lock) => Some(lock.lock().await),
                None => None,
            };
            next_local_usage = self
                .prepare_write_quota_local(
                    key,
                    size,
                    if_match.as_ref(),
                    absent,
                    quota,
                    usage_guard.as_deref_mut(),
                )
                .await?;
        }

        let mut headers = HeaderMap::new();
        header(&mut headers, "content-type", &media_type);
        header(&mut headers, "content-length", &size.to_string());
        header(&mut headers, SHA256_HEADER, &digest);
        if let Some(metadata) = &metadata {
            let encoded = values::base64url(values::encode(metadata).as_bytes());
            header(&mut headers, METADATA_HEADER, &encoded);
        }
        if let Some(etag) = &if_match {
            headers.insert(hyper::header::IF_MATCH, etag.clone());
        }
        if absent {
            header(&mut headers, "if-none-match", "*");
        }
        // Invalidate local cached usage BEFORE executing the S3 PUT so uncertain
        // outcomes force an authoritative rescan on the next check.
        if !use_pg
            && let Some(slot) = usage_guard.as_deref_mut()
        {
            *slot = None;
        }
        let body = reqwest::Body::wrap_stream(ReaderStream::new(file));
        let url = self.bucket.url(Some(&self.object(key)), &[]);
        let response = match self
            .bucket
            .send(Method::PUT, url, headers, &digest, Some(body))
            .await
        {
            Ok(resp) if resp.status().is_success() => {
                if let Some(reservation) = pg_reservation.take() {
                    reservation.settle_success().await;
                }
                resp
            }
            Ok(resp) => {
                if let Some(reservation) = pg_reservation.take() {
                    reservation.release_dirty().await;
                }
                return Err(failure(resp).await);
            }
            Err(err) => {
                if let Some(reservation) = pg_reservation.take() {
                    reservation.release_dirty().await;
                }
                return Err(err);
            }
        };
        if !use_pg
            && let Some(updated) = next_local_usage
            && let Some(slot) = usage_guard.as_deref_mut()
        {
            *slot = Some(crate::storage::CachedTenantUsage {
                usage: updated,
                version: 0,
            });
        }
        let mut object = json!({
            "store": self.name, "key": key, "size_bytes": size, "content_type": media_type,
            "etag": response.headers().get("etag").and_then(|value| value.to_str().ok()).unwrap_or_default(),
            "sha256": digest, "modified_at": stamp(OffsetDateTime::now_utc()),
        });
        if !self.tenant.is_empty() {
            object["tenant"] = json!(self.tenant);
        }
        if let Some(metadata) = metadata {
            object["metadata"] = metadata;
        }
        Ok(json_reply(StatusCode::CREATED, &object))
    }

    /// Deletes `key`. `If-Match` is forwarded on the signed `DELETE` request
    /// for atomic backend enforcement and checked via `HEAD` first for
    /// backends that do not implement conditional deletes; `If-None-Match: *`
    /// checks absence first. Deleting an absent object succeeds, as it does
    /// locally.
    async fn delete(
        &self,
        request: &HeaderMap,
        key: &str,
        quota: crate::plan::StorageQuota,
        quota_tracker: Option<&crate::storage::QuotaTracker>,
        db: Option<&crate::database::Pool>,
    ) -> Result<Reply, Fault> {
        let object = self.object(key);
        let (if_match, absent) = preconditions(request)?;
        let quota_key = self.quota_key();
        let pg_pool = db.filter(|_| crate::plan::resolve_app_database_url().is_ok());
        let use_pg = pg_pool.is_some();
        let track_quota = quota.is_enabled()
            || quota_tracker.is_some_and(|tracker| tracker.has_partition(&quota_key));
        let partition_lock = (!use_pg && track_quota)
            .then(|| quota_tracker.map(|tracker| tracker.partition_lock(&quota_key)))
            .flatten();
        let mut usage_guard = match &partition_lock {
            Some(lock) => Some(lock.lock().await),
            None => None,
        };
        let base_usage = usage_guard.as_deref().copied().flatten().map(|c| c.usage);
        let mut deleted_size: Option<u64> = None;
        let mut pg_reservation: Option<PgQuotaReservationGuard> = None;
        if let Some(pool) = pg_pool.filter(|_| track_quota) {
            let Some(reservation) = self
                .pg_reserve_delete(
                    quota_tracker,
                    pool,
                    &quota_key,
                    key,
                    if_match.as_ref(),
                    absent,
                )
                .await?
            else {
                return Ok(empty(StatusCode::NO_CONTENT));
            };
            pg_reservation = Some(reservation);
        } else if if_match.is_some() || absent || base_usage.is_some() {
            let current = self.bucket.head(&object).await?;
            if if_match.is_some() || absent {
                let matches = match (&current, &if_match) {
                    (Some(_), None) => false,
                    (None, None) => true,
                    (Some(headers), Some(expected)) => headers.get("etag") == Some(expected),
                    (None, Some(_)) => false,
                };
                if !matches {
                    return Err(precondition_failed());
                }
            }
            if current.is_none() {
                return Ok(empty(StatusCode::NO_CONTENT));
            }
            deleted_size = current.as_ref().and_then(|headers| {
                headers
                    .get("content-length")
                    .and_then(|value| value.to_str().ok())
                    .and_then(|value| value.parse::<u64>().ok())
            });
        }
        // Invalidate local cached usage BEFORE executing DELETE so uncertain outcomes
        // force an authoritative rescan on the next check.
        if let Some(slot) = usage_guard.as_deref_mut() {
            *slot = None;
        }
        let mut headers = HeaderMap::new();
        if let Some(expected) = &if_match {
            headers.insert(hyper::header::IF_MATCH, expected.clone());
        }
        let url = self.bucket.url(Some(&object), &[]);
        let response = match self
            .bucket
            .send(Method::DELETE, url, headers, EMPTY_PAYLOAD, None)
            .await
        {
            Ok(resp) if resp.status().is_success() || resp.status() == StatusCode::NOT_FOUND => {
                resp
            }
            Ok(resp) => {
                if let Some(reservation) = pg_reservation.take() {
                    reservation.release_dirty().await;
                }
                return Err(failure(resp).await);
            }
            Err(err) => {
                if let Some(reservation) = pg_reservation.take() {
                    reservation.release_dirty().await;
                }
                return Err(err);
            }
        };
        if let Some(reservation) = pg_reservation.take() {
            if response.status() == StatusCode::NOT_FOUND {
                // Object disappeared between HEAD and DELETE; mark dirty so the
                // next check reconciles against S3 instead of subtracting blindly.
                reservation.release_dirty().await;
            } else {
                reservation.settle_success().await;
            }
        } else if let Some(mut usage) = base_usage {
            if response.status() != StatusCode::NOT_FOUND
                && let Some(prev_size) = deleted_size
            {
                usage.bytes = usage.bytes.saturating_sub(prev_size);
                usage.objects = usage.objects.saturating_sub(1);
            }
            if let Some(slot) = usage_guard.as_deref_mut() {
                *slot = Some(crate::storage::CachedTenantUsage { usage, version: 0 });
            }
        }
        Ok(empty(StatusCode::NO_CONTENT))
    }

    /// Deletes every object under `prefix` within this partition.
    async fn delete_prefix(
        &self,
        request: &HeaderMap,
        prefix: &str,
        quota: crate::plan::StorageQuota,
        quota_tracker: Option<&crate::storage::QuotaTracker>,
        db: Option<&crate::database::Pool>,
    ) -> Result<Reply, Fault> {
        if request.contains_key(hyper::header::IF_MATCH)
            || request.contains_key(hyper::header::IF_NONE_MATCH)
        {
            return Err(Fault::invalid());
        }
        let quota_key = self.quota_key();
        let pg_pool = db.filter(|_| crate::plan::resolve_app_database_url().is_ok());
        let use_pg = pg_pool.is_some();
        let track_quota = quota.is_enabled()
            || quota_tracker.is_some_and(|tracker| tracker.has_partition(&quota_key));
        let partition_lock = (!use_pg && track_quota)
            .then(|| quota_tracker.map(|tracker| tracker.partition_lock(&quota_key)))
            .flatten();
        let mut usage_guard = match &partition_lock {
            Some(lock) => Some(lock.lock().await),
            None => None,
        };
        let base_usage = usage_guard.as_deref().copied().flatten().map(|c| c.usage);
        // Mark local cached usage dirty BEFORE deleting any object under `prefix`.
        if let Some(slot) = usage_guard.as_deref_mut() {
            *slot = None;
        }
        let pg_start_version = if let Some(pool) = pg_pool.filter(|_| track_quota) {
            Some(
                self.pg_snapshot_version(quota_tracker, pool, &quota_key)
                    .await?,
            )
        } else {
            None
        };
        let mut pg_dirty_guard = pg_pool
            .filter(|_| track_quota)
            .map(|pool| PgDirtyOnDropGuard::new(pool.clone(), quota_key.clone()));
        let full_prefix = format!("{}{prefix}", self.root);
        let mut token: Option<String> = None;
        let mut deleted_bytes = 0u64;
        let mut deleted_objects = 0u64;
        let delete_loop_result: Result<(), Fault> = async {
            loop {
                let mut parameters = vec![
                    ("list-type", "2"),
                    ("prefix", full_prefix.as_str()),
                    ("max-keys", "1000"),
                ];
                if let Some(current) = token.as_deref() {
                    parameters.push(("continuation-token", current));
                }
                let url = self.bucket.url(None, &parameters);
                let response = self
                    .bucket
                    .send(Method::GET, url, HeaderMap::new(), EMPTY_PAYLOAD, None)
                    .await?;
                if !response.status().is_success() {
                    return Err(failure(response).await);
                }
                let document = read_text(response, LIST_LIMIT).await?;
                let entries: Vec<(String, u64)> = elements(&document, "Contents")
                    .filter_map(|entry| {
                        let object = element(entry, "Key").map(unescape)?;
                        let size = element(entry, "Size")
                            .and_then(|value| value.parse::<u64>().ok())
                            .unwrap_or(0);
                        Some((object, size))
                    })
                    .filter(|(object, _)| {
                        object
                            .strip_prefix(&self.root)
                            .is_some_and(|relative| {
                                relative.starts_with(prefix) && path_valid(relative, false)
                            })
                    })
                    .collect();
                for (object, size) in entries {
                    let url = self.bucket.url(Some(&object), &[]);
                    let expected_suffix = object
                        .split('/')
                        .map(encode)
                        .collect::<Vec<_>>()
                        .join("/");
                    let expected_path = if self.bucket.path_style {
                        format!("/{}/{expected_suffix}", encode(&self.bucket.bucket))
                    } else {
                        format!("/{expected_suffix}")
                    };
                    if url.path() != expected_path {
                        return Err(Fault::internal("storage backend returned an unsafe key"));
                    }
                    let delete = self
                        .bucket
                        .send(Method::DELETE, url, HeaderMap::new(), EMPTY_PAYLOAD, None)
                        .await?;
                    if !delete.status().is_success() && delete.status() != StatusCode::NOT_FOUND {
                        return Err(failure(delete).await);
                    }
                    if delete.status() != StatusCode::NOT_FOUND {
                        deleted_bytes = deleted_bytes.saturating_add(size);
                        deleted_objects = deleted_objects.saturating_add(1);
                    }
                }
                if element(&document, "IsTruncated") == Some("true")
                    && let Some(next) = element(&document, "NextContinuationToken").map(unescape)
                {
                    token = Some(next);
                } else {
                    break;
                }
            }
            Ok(())
        }
        .await;
        if let Err(err) = delete_loop_result {
            if let Some(guard) = pg_dirty_guard.take() {
                guard.mark_dirty_now().await;
            }
            return Err(err);
        }
        if let Some(pool) = pg_pool.filter(|_| track_quota) {
            if deleted_objects == 0 {
                if let Some(guard) = pg_dirty_guard.take() {
                    guard.disarm();
                }
            } else if let Some(start_version) = pg_start_version
                && self
                    .pg_apply_prefix_delete_delta(
                        quota_tracker,
                        pool,
                        &quota_key,
                        start_version,
                        deleted_bytes,
                        deleted_objects,
                    )
                    .await
                    .is_ok()
            {
                if let Some(guard) = pg_dirty_guard.take() {
                    guard.disarm();
                }
            } else if let Some(guard) = pg_dirty_guard.take() {
                guard.mark_dirty_now().await;
            }
        } else if let Some(mut usage) = base_usage {
            usage.bytes = usage.bytes.saturating_sub(deleted_bytes);
            usage.objects = usage.objects.saturating_sub(deleted_objects);
            if let Some(slot) = usage_guard.as_deref_mut() {
                *slot = Some(crate::storage::CachedTenantUsage { usage, version: 0 });
            }
        }
        Ok(empty(StatusCode::NO_CONTENT))
    }

    /// Lists one page with `ListObjectsV2`. Keys and prefixes are relative
    /// to the partition; the cursor wraps the backend's continuation token
    /// and is bound to this store, tenant, prefix and delimiter.
    async fn list(&self, query: &BTreeMap<String, Vec<String>>) -> Result<Reply, Fault> {
        let value = |key: &str| {
            query
                .get(key)
                .and_then(|values| values.first())
                .map_or("", String::as_str)
        };
        let (prefix, delimiter) = (value("prefix"), value("delimiter"));
        let limit = get_usize(query, "limit")?
            .filter(|limit| *limit != 0)
            .unwrap_or(100)
            .min(1000);
        if !path_valid(prefix, true) || !matches!(delimiter, "" | "/") {
            return Err(Fault::invalid());
        }
        let binding = hex(&Sha256::digest(
            values::encode(&json!(["s3-list", self.root, prefix, delimiter])).as_bytes(),
        ));
        let cursor = value("cursor");
        let token = if cursor.is_empty() {
            None
        } else {
            let decoded = (cursor.len() <= CURSOR_LIMIT)
                .then(|| URL_SAFE_NO_PAD.decode(cursor).ok())
                .flatten()
                .and_then(|raw| values::parse(&raw).ok())
                .filter(|cursor| cursor["binding"] == binding.as_str())
                .ok_or_else(Fault::invalid)?;
            Some(
                decoded["token"]
                    .as_str()
                    .ok_or_else(Fault::invalid)?
                    .to_owned(),
            )
        };
        let full_prefix = format!("{}{prefix}", self.root);
        let limit = limit.to_string();
        let mut parameters = vec![
            ("list-type", "2"),
            ("prefix", full_prefix.as_str()),
            ("max-keys", limit.as_str()),
        ];
        if !delimiter.is_empty() {
            parameters.push(("delimiter", delimiter));
        }
        if let Some(token) = &token {
            parameters.push(("continuation-token", token));
        }
        let url = self.bucket.url(None, &parameters);
        let response = self
            .bucket
            .send(Method::GET, url, HeaderMap::new(), EMPTY_PAYLOAD, None)
            .await?;
        if !response.status().is_success() {
            return Err(failure(response).await);
        }
        let document = read_text(response, LIST_LIMIT).await?;
        let relative = |key: String| key.strip_prefix(&self.root).map(str::to_owned);
        let mut objects = Vec::new();
        for entry in elements(&document, "Contents") {
            let Some(key) = element(entry, "Key").map(unescape).and_then(relative) else {
                continue;
            };
            let mut object = json!({
                "store": self.name, "key": key,
                "size_bytes": element(entry, "Size").and_then(|size| size.parse::<u64>().ok()).unwrap_or_default(),
                "etag": element(entry, "ETag").map(unescape).unwrap_or_default(),
                "modified_at": element(entry, "LastModified")
                    .and_then(|at| OffsetDateTime::parse(at, &time::format_description::well_known::Rfc3339).ok())
                    .map(stamp).unwrap_or_default(),
            });
            if !self.tenant.is_empty() {
                object["tenant"] = json!(self.tenant);
            }
            objects.push(object);
        }
        let prefixes: Vec<_> = elements(&document, "CommonPrefixes")
            .filter_map(|entry| element(entry, "Prefix").map(unescape).and_then(relative))
            .collect();
        let mut result = json!({"objects": objects});
        if !prefixes.is_empty() {
            result["prefixes"] = json!(prefixes);
        }
        if element(&document, "IsTruncated") == Some("true")
            && let Some(next) = element(&document, "NextContinuationToken").map(unescape)
        {
            let cursor = json!({"binding": binding, "token": next});
            result["next_cursor"] = json!(values::base64url(values::encode(&cursor).as_bytes()));
        }
        Ok(json_reply(StatusCode::OK, &result))
    }
}

/// The `If-Match` etag and whether `If-None-Match: *` asks for an absent
/// object. Both at once can never hold.
fn preconditions(headers: &HeaderMap) -> Result<(Option<HeaderValue>, bool), Fault> {
    let if_match = headers
        .get(hyper::header::IF_MATCH)
        .filter(|value| !value.is_empty())
        .cloned();
    let absent = headers
        .get(hyper::header::IF_NONE_MATCH)
        .is_some_and(|value| value == "*");
    if absent && if_match.is_some() {
        return Err(Fault::invalid());
    }
    Ok((if_match, absent))
}

/// Writes the request body to an unlinked temporary file. S3 needs the
/// length and digest before the upload starts, and the signed digest lets
/// the backend reject a payload altered in transit.
async fn spool<B>(mut body: B, limit: Option<u64>) -> Result<(tokio::fs::File, u64, String), Fault>
where
    B: Body<Data = Bytes> + Unpin,
    B::Error: Display,
{
    let file = tempfile::tempfile().map_err(Fault::internal)?;
    let mut file = tokio::fs::File::from_std(file);
    let mut hash = Sha256::new();
    let mut size = 0_u64;
    while let Some(frame) = body.frame().await {
        if let Ok(bytes) = frame.map_err(|_| Fault::invalid())?.into_data() {
            size = size
                .checked_add(bytes.len() as u64)
                .ok_or_else(Fault::invalid)?;
            if limit.is_some_and(|limit| limit > 0 && size > limit) {
                return Err(Fault::new(
                    413,
                    "resource_exhausted",
                    "storage object exceeds size limit",
                ));
            }
            file.write_all(&bytes).await.map_err(Fault::internal)?;
            hash.update(&bytes);
        }
    }
    file.flush().await.map_err(Fault::internal)?;
    file.rewind().await.map_err(Fault::internal)?;
    Ok((file, size, hex(&hash.finalize())))
}

fn stream(response: reqwest::Response) -> crate::host::Body {
    let stream = futures_util::StreamExt::map(response.bytes_stream(), |chunk| {
        chunk.map(Frame::data).map_err(std::io::Error::other)
    });
    StreamBody::new(stream).boxed_unsync()
}

async fn read_text(response: reqwest::Response, limit: usize) -> Result<String, Fault> {
    let mut stream = response.bytes_stream();
    let mut data = Vec::new();
    while let Some(chunk) = futures_util::StreamExt::next(&mut stream).await {
        data.extend_from_slice(&chunk.map_err(|_| unavailable())?);
        if data.len() > limit {
            return Err(Fault::internal("storage listing exceeds its limit"));
        }
    }
    String::from_utf8(data).map_err(Fault::internal)
}

fn not_found() -> Fault {
    Fault::new(404, "not_found", "storage object is unavailable")
}

fn precondition_failed() -> Fault {
    Fault::new(412, "failed_precondition", "storage precondition failed")
}

fn unavailable() -> Fault {
    Fault::new(503, "unavailable", "storage backend is unavailable")
}

/// Maps a backend error to the storage failure a worker sees. The backend's
/// error code is logged for the operator; its message never reaches the worker.
async fn failure(response: reqwest::Response) -> Fault {
    let status = response.status();
    let code = read_text(response, 64 << 10)
        .await
        .ok()
        .and_then(|body| element(&body, "Code").map(unescape))
        .unwrap_or_default();
    match status.as_u16() {
        404 => not_found(),
        // A concurrent conditional write answers 409.
        409 | 412 => precondition_failed(),
        400 | 411 | 413 | 414 | 416 => {
            eprintln!("storage backend rejected a request: {status} {code}");
            Fault::invalid()
        }
        401 | 403 => {
            eprintln!("storage backend refused access: {status} {code}");
            Fault::forbidden()
        }
        _ => {
            eprintln!("storage backend failed: {status} {code}");
            unavailable()
        }
    }
}

/// The contents of each `<name>…</name>` element. S3 list results do not
/// nest an element in one of the same name.
fn elements<'a>(xml: &'a str, name: &str) -> impl Iterator<Item = &'a str> {
    let open = format!("<{name}>");
    let close = format!("</{name}>");
    let mut rest = xml;
    std::iter::from_fn(move || {
        let start = rest.find(&open)? + open.len();
        let end = rest[start..].find(&close)? + start;
        let content = &rest[start..end];
        rest = &rest[end + close.len()..];
        Some(content)
    })
}

fn element<'a>(xml: &'a str, name: &str) -> Option<&'a str> {
    elements(xml, name).next()
}

/// Decodes XML character and entity references.
fn unescape(text: &str) -> String {
    let mut output = String::with_capacity(text.len());
    let mut rest = text;
    while let Some(start) = rest.find('&') {
        output.push_str(&rest[..start]);
        rest = &rest[start..];
        let Some(end) = rest.find(';') else { break };
        let entity = &rest[1..end];
        let decoded = match entity {
            "amp" => Some('&'),
            "lt" => Some('<'),
            "gt" => Some('>'),
            "quot" => Some('"'),
            "apos" => Some('\''),
            _ => entity
                .strip_prefix("#x")
                .map(|hex| u32::from_str_radix(hex, 16))
                .or_else(|| entity.strip_prefix('#').map(str::parse))
                .and_then(Result::ok)
                .and_then(char::from_u32),
        };
        match decoded {
            Some(character) => {
                output.push(character);
                rest = &rest[end + 1..];
            }
            None => {
                output.push('&');
                rest = &rest[1..];
            }
        }
    }
    output.push_str(rest);
    output
}

/// Decodes a percent-encoded URL path component (used by tests to read the
/// keys a request addressed).
#[cfg(test)]
pub(crate) fn decode(value: &str) -> String {
    percent_encoding::percent_decode_str(value)
        .decode_utf8_lossy()
        .into_owned()
}

#[cfg(test)]
#[path = "s3_storage_test.rs"]
mod tests;
