use std::fmt::{self, Write};

use bytes::Bytes;
use http_body_util::{BodyExt, StreamBody};
use hyper::body::Incoming;
use hyper::header::{CONTENT_TYPE, HeaderMap, IF_MATCH, IF_NONE_MATCH};
use hyper::{Method, Response, StatusCode};
use tokio::io::AsyncRead;
use tokio_util::io::ReaderStream;

use crate::{Context, Error, FramedStream, Result, full, serde_json};

const MAX_STORAGE_ERROR_BYTES: usize = 16 << 10;

/// Structured quota metadata decoded from a Host `413 storage_quota_exceeded` response.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct StorageQuotaExceeded {
    pub store: String,
    pub tenant_id: String,
    pub resource: String,
    pub limit: u64,
    pub current: u64,
    pub requested: u64,
}

/// Typed storage capability error preserving the Host's structured error code,
/// HTTP status, message, and optional per-tenant quota metadata.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct StorageError {
    pub status: u16,
    pub code: String,
    pub message: String,
    pub quota: Option<StorageQuotaExceeded>,
}

impl StorageError {
    pub fn is_quota_exceeded(&self) -> bool {
        self.code == "storage_quota_exceeded"
    }
}

impl fmt::Display for StorageError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if self.message.is_empty() {
            write!(f, "storage error {} (HTTP {})", self.code, self.status)
        } else {
            write!(
                f,
                "storage error {} (HTTP {}): {}",
                self.code, self.status, self.message
            )
        }
    }
}

impl std::error::Error for StorageError {}

pub struct StorageRead {
    pub headers: HeaderMap,
    body: Incoming,
}

impl StorageRead {
    pub async fn next_chunk(&mut self) -> Result<Option<Bytes>> {
        while let Some(frame) = self.body.frame().await {
            if let Ok(data) = frame?.into_data() {
                return Ok(Some(data));
            }
        }
        Ok(None)
    }
}

#[derive(Default)]
pub struct StorageWriteOptions<'a> {
    pub content_type: Option<&'a str>,
    pub if_match: Option<&'a str>,
    pub if_none_match: bool,
}

impl Context {
    pub async fn storage_read(&self, store: &str, key: &str) -> Result<StorageRead> {
        let path = object_path("read", store, key);
        let request = self.worker_request(Method::GET, &path, full(Bytes::new()))?;
        let response = self.host.send(request).await?;
        if response.status() != StatusCode::OK {
            return Err(decode_storage_error("read", store, response).await);
        }
        let (parts, body) = response.into_parts();
        Ok(StorageRead {
            headers: parts.headers,
            body,
        })
    }

    pub async fn storage_write(
        &self,
        store: &str,
        key: &str,
        body: impl AsyncRead + Send + 'static,
        options: StorageWriteOptions<'_>,
    ) -> Result<serde_json::Value> {
        let stream = FramedStream {
            prefix: None,
            stream: ReaderStream::new(Box::pin(body)),
            _cancel_on_drop: None,
        };
        let body = StreamBody::new(stream).map_err(Error::from).boxed_unsync();
        let path = object_path("write", store, key);
        let mut request = self.worker_request(Method::PUT, &path, body)?;
        let headers = request.headers_mut();
        if let Some(media_type) = options.content_type {
            headers.insert(CONTENT_TYPE, media_type.parse()?);
        }
        if let Some(etag) = options.if_match {
            headers.insert(IF_MATCH, etag.parse()?);
        }
        if options.if_none_match {
            headers.insert(IF_NONE_MATCH, "*".parse()?);
        }
        let reply = self.host.send(request).await?;
        if reply.status() != StatusCode::CREATED {
            return Err(decode_storage_error("write", store, reply).await);
        }
        let data = http_body_util::Limited::new(reply.into_body(), crate::MAX_METADATA)
            .collect()
            .await?
            .to_bytes();
        Ok(serde_json::from_slice(&data)?)
    }

    pub async fn storage_delete(
        &self,
        store: &str,
        key: &str,
        if_match: Option<&str>,
    ) -> Result<()> {
        let path = object_path("delete", store, key);
        let mut request = self.worker_request(Method::DELETE, &path, full(Bytes::new()))?;
        if let Some(etag) = if_match {
            request.headers_mut().insert(IF_MATCH, etag.parse()?);
        }
        let response = self.host.send(request).await?;
        if response.status() != StatusCode::NO_CONTENT {
            return Err(decode_storage_error("delete", store, response).await);
        }
        Ok(())
    }

    pub async fn storage_list(
        &self,
        store: &str,
        prefix: &str,
        cursor: &str,
        limit: u32,
    ) -> Result<serde_json::Value> {
        let path = format!(
            "storage/list?store={}&prefix={}&cursor={}&limit={limit}",
            encode_query(store),
            encode_query(prefix),
            encode_query(cursor)
        );
        let request = self.worker_request(Method::GET, &path, full(Bytes::new()))?;
        Ok(serde_json::from_slice(
            &self.read_capability(request).await?,
        )?)
    }

    pub async fn storage_commit_staged(
        &self,
        store: &str,
        key: &str,
        staging_id: &str,
        options: StorageWriteOptions<'_>,
    ) -> Result<serde_json::Value> {
        let mut payload = serde_json::json!({
            "staging_id": staging_id,
            "if_none_match": options.if_none_match,
        });
        if let Some(content_type) = options.content_type {
            payload["content_type"] = serde_json::json!(content_type);
        }
        if let Some(etag) = options.if_match {
            payload["if_match"] = serde_json::json!(etag);
        }
        let encoded = serde_json::to_vec(&payload)?;
        let path = object_path("commit", store, key);
        let mut request = self.worker_request(Method::POST, &path, full(encoded))?;
        request
            .headers_mut()
            .insert(CONTENT_TYPE, "application/json".parse()?);
        let reply = self.host.send(request).await?;
        if reply.status() != StatusCode::CREATED {
            return Err(decode_storage_error("commit", store, reply).await);
        }
        let data = http_body_util::Limited::new(reply.into_body(), crate::MAX_METADATA)
            .collect()
            .await?
            .to_bytes();
        Ok(serde_json::from_slice(&data)?)
    }

    pub async fn storage_discard_staged(&self, staging_id: &str) -> Result<()> {
        let encoded = serde_json::to_vec(&serde_json::json!({"staging_id": staging_id}))?;
        let mut request = self.worker_request(Method::POST, "storage/discard", full(encoded))?;
        request
            .headers_mut()
            .insert(CONTENT_TYPE, "application/json".parse()?);
        let reply = self.host.send(request).await?;
        if reply.status() != StatusCode::NO_CONTENT {
            return Err(decode_storage_error("discard", "", reply).await);
        }
        Ok(())
    }
}

async fn decode_storage_error(op: &str, store: &str, reply: Response<Incoming>) -> Error {
    let status = reply.status().as_u16();
    let raw = http_body_util::Limited::new(reply.into_body(), MAX_STORAGE_ERROR_BYTES)
        .collect()
        .await
        .ok()
        .map(|collected| collected.to_bytes());
    Box::new(parse_storage_error(
        op,
        store,
        status,
        raw.as_deref().unwrap_or(&[]),
    ))
}

fn parse_storage_error(op: &str, store: &str, status: u16, body: &[u8]) -> StorageError {
    if let Ok(value) = serde_json::from_slice::<serde_json::Value>(body)
        && let Some(code) = value["code"].as_str().filter(|c| !c.is_empty())
    {
        let message = value["message"].as_str().unwrap_or_default().to_owned();
        let quota = if code == "storage_quota_exceeded" {
            let details = &value["details"];
            let detail_store = details["store"]
                .as_str()
                .filter(|s| !s.is_empty())
                .unwrap_or(store)
                .to_owned();
            let tenant_id = details["tenant_id"].as_str().unwrap_or_default().to_owned();
            let resource = details["resource"]
                .as_str()
                .or_else(|| details["quota"].as_str())
                .unwrap_or_default()
                .to_owned();
            let limit = details["limit"].as_u64().unwrap_or(0);
            let current = details["current"].as_u64().unwrap_or(0);
            let requested = details["requested"]
                .as_u64()
                .or_else(|| details["projected"].as_u64())
                .unwrap_or(0);
            Some(StorageQuotaExceeded {
                store: detail_store,
                tenant_id,
                resource,
                limit,
                current,
                requested,
            })
        } else {
            None
        };
        return StorageError {
            status,
            code: code.to_owned(),
            message,
            quota,
        };
    }
    StorageError {
        status,
        code: "storage_error".to_owned(),
        message: format!("storage {op} returned HTTP {status}"),
        quota: None,
    }
}

fn object_path(action: &str, store: &str, key: &str) -> String {
    format!(
        "storage/{action}?store={}&key={}",
        encode_query(store),
        encode_query(key)
    )
}

fn encode_query(input: &str) -> String {
    let mut output = String::with_capacity(input.len());
    for byte in input.bytes() {
        match byte {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'.' | b'_' | b'~' => {
                output.push(char::from(byte))
            }
            _ => write!(output, "%{byte:02X}").expect("write into string"),
        }
    }
    output
}

#[cfg(test)]
mod tests {
    use super::*;
    use hyper::service::service_fn;
    use hyper_util::rt::{TokioExecutor, TokioIo};
    use tokio::net::UnixListener;

    #[test]
    fn parse_storage_error_preserves_quota_exceeded_code_and_metadata() {
        let body = serde_json::to_vec(&serde_json::json!({
            "code": "storage_quota_exceeded",
            "diagnostic": "SCN8014",
            "message": "tenant storage quota exceeded",
            "details": {
                "store": "assets",
                "tenant_id": "tenant-42",
                "resource": "bytes",
                "limit": 1024,
                "current": 900,
                "requested": 1200
            }
        }))
        .unwrap();
        let err = parse_storage_error("commit", "assets", 413, &body);
        assert_eq!(err.status, 413);
        assert_eq!(err.code, "storage_quota_exceeded");
        assert!(err.is_quota_exceeded());
        assert_eq!(err.message, "tenant storage quota exceeded");
        assert_eq!(
            err.quota,
            Some(StorageQuotaExceeded {
                store: "assets".into(),
                tenant_id: "tenant-42".into(),
                resource: "bytes".into(),
                limit: 1024,
                current: 900,
                requested: 1200,
            })
        );
    }

    #[test]
    fn storage_write_and_commit_staged_decode_structured_413_quota_error() {
        crate::run(async {
            let dir = std::env::temp_dir().join(format!(
                "scenery-sdk-quota-test-{}",
                std::process::id()
            ));
            let _ = std::fs::create_dir_all(&dir);
            let sock = dir.join("host.sock");
            let _ = std::fs::remove_file(&sock);
            let listener = UnixListener::bind(&sock).unwrap();

            let server = tokio::spawn(async move {
                loop {
                    let Ok((stream, _)) = listener.accept().await else {
                        break;
                    };
                    tokio::spawn(async move {
                        let svc = service_fn(|_req: hyper::Request<Incoming>| async move {
                            let body = serde_json::to_vec(&serde_json::json!({
                                "code": "storage_quota_exceeded",
                                "diagnostic": "SCN8014",
                                "message": "tenant storage quota exceeded",
                                "details": {
                                    "store": "files",
                                    "tenant_id": "t-1",
                                    "resource": "objects",
                                    "limit": 2,
                                    "current": 2,
                                    "requested": 3
                                }
                            }))
                            .unwrap();
                            let mut resp = Response::new(full(body));
                            *resp.status_mut() = StatusCode::PAYLOAD_TOO_LARGE;
                            resp.headers_mut()
                                .insert(CONTENT_TYPE, "application/json".parse().unwrap());
                            Ok::<_, std::convert::Infallible>(resp)
                        });
                        let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                            .serve_connection(TokioIo::new(stream), svc)
                            .await;
                    });
                }
            });

            let ctx = crate::Context::test_with_host(&sock, "tok", "scope-1");
            let write_err = ctx
                .storage_write(
                    "files",
                    "a.bin",
                    std::io::Cursor::new(b"abc".to_vec()),
                    StorageWriteOptions::default(),
                )
                .await
                .unwrap_err();
            let typed_write = write_err
                .downcast_ref::<StorageError>()
                .expect("expected StorageError from storage_write");
            assert!(typed_write.is_quota_exceeded());
            assert_eq!(typed_write.status, 413);
            let quota = typed_write.quota.as_ref().expect("expected quota details");
            assert_eq!(quota.store, "files");
            assert_eq!(quota.tenant_id, "t-1");
            assert_eq!(quota.resource, "objects");
            assert_eq!(quota.limit, 2);
            assert_eq!(quota.current, 2);
            assert_eq!(quota.requested, 3);

            let commit_err = ctx
                .storage_commit_staged(
                    "files",
                    "b.bin",
                    "0123456789abcdef0123456789abcdef",
                    StorageWriteOptions::default(),
                )
                .await
                .unwrap_err();
            let typed_commit = commit_err
                .downcast_ref::<StorageError>()
                .expect("expected StorageError from storage_commit_staged");
            assert!(typed_commit.is_quota_exceeded());
            assert_eq!(typed_commit.quota.as_ref(), Some(quota));

            server.abort();
            let _ = std::fs::remove_file(&sock);
            let _ = std::fs::remove_dir(&dir);
            Ok::<(), Error>(())
        })
        .unwrap();
    }
}
