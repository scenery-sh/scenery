use std::collections::HashMap;
use std::io;
use std::path::{Path, PathBuf};
use std::sync::{LazyLock, Mutex};
use std::time::{Duration, SystemTime};

use bytes::Bytes;
use http_body_util::{BodyExt, StreamBody};
use hyper::body::{Frame, Incoming};
use hyper::{Method, Request, StatusCode};
use hyper_util::rt::TokioIo;
use percent_encoding::percent_decode_str;
use regex::Regex;
use serde_json::json;
use sha2::{Digest, Sha256};
use tokio::io::{AsyncReadExt, AsyncSeekExt, copy_bidirectional};
use tokio_util::io::ReaderStream;

use crate::csp::FrontendCspPolicy;
use crate::host::{Reply, body, empty, header, json_reply};
use crate::plan::Frontend;

static HASHED_ASSET: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"-[a-zA-Z0-9_-]{8,}\.[a-zA-Z0-9]+$").expect("valid asset pattern")
});

/// The ETag of a file with the size and modification time it was computed
/// for.
struct Tagged {
    size: u64,
    modified: SystemTime,
    tag: String,
}

/// The ETags of the served files by path. Hashing a file on every request
/// made a revalidation or a range read cost as much as the whole transfer.
static ETAGS: LazyLock<Mutex<HashMap<PathBuf, Tagged>>> = LazyLock::new(Mutex::default);

/// A file is remembered only once it has been quiet for this long: a rewrite
/// within the resolution of its timestamp would otherwise keep its stamp.
const SETTLED: Duration = Duration::from_secs(2);

pub(crate) async fn serve(
    frontend: Option<&Frontend>,
    development: bool,
    request: Request<Incoming>,
) -> Reply {
    let Some(frontend) = frontend else {
        return not_found();
    };
    let Ok(decoded) = percent_decode_str(request.uri().path()).decode_utf8() else {
        return not_found();
    };
    if decoded.to_ascii_lowercase().contains("scenery")
        || frontend.reserved.iter().any(|prefix| {
            let prefix = prefix.trim_end_matches('/');
            !prefix.is_empty()
                && (decoded == prefix
                    || decoded
                        .strip_prefix(prefix)
                        .is_some_and(|tail| tail.starts_with('/')))
        })
    {
        return not_found();
    }
    if let Some(upstream) = &frontend.upstream {
        let dev_csp = frontend.csp.as_ref().map(|csp| csp.policy(true));
        return match proxy(upstream, dev_csp, request).await {
            Ok(reply) => reply,
            Err(_) => empty(StatusCode::BAD_GATEWAY),
        };
    }
    if request.method() != Method::GET && request.method() != Method::HEAD {
        let mut response = empty(StatusCode::METHOD_NOT_ALLOWED);
        header(response.headers_mut(), "allow", "GET, HEAD");
        return response;
    }
    let name = decoded.strip_prefix('/').unwrap_or_default();
    let validated = name.strip_suffix('/').unwrap_or(name);
    if !name.is_empty() && !valid_path(validated) || name.ends_with(".br") || name.ends_with(".gz")
    {
        return not_found();
    }
    let mut selected = name;
    let mut path = asset(&frontend.root, selected).await;
    let accept = request
        .headers()
        .get("accept")
        .and_then(|value| value.to_str().ok())
        .unwrap_or_default();
    if path.is_none()
        && (name.is_empty()
            || Path::new(validated).extension().is_none()
                && (accept.is_empty() || accept.contains("text/html") || accept.contains("*/*")))
    {
        selected = "index.html";
        path = asset(&frontend.root, selected).await;
    }
    let Some(mut path) = path else {
        return not_found();
    };
    let media = mime_guess::from_path(selected).first_or_octet_stream();
    let is_html = matches!(media.essence_str(), "text/html" | "application/xhtml+xml");
    let active_csp = is_html
        .then(|| frontend.csp.as_ref().map(|csp| csp.policy(development)))
        .flatten();
    if let Some(policy) = active_csp
        && policy.nonce
    {
        return serve_nonced_html(&path, media.essence_str(), request.method(), policy).await;
    }
    let brotli = asset(&frontend.root, &format!("{selected}.br")).await;
    let gzip = asset(&frontend.root, &format!("{selected}.gz")).await;
    let vary = brotli.is_some() || gzip.is_some();
    let accepted = request
        .headers()
        .get("accept-encoding")
        .and_then(|v| v.to_str().ok())
        .unwrap_or("");
    let encoding = select_encoding(accepted, brotli.is_some(), gzip.is_some());
    if let Some(variant) = match encoding {
        "br" => brotli,
        "gzip" => gzip,
        _ => None,
    } {
        path = variant;
    }
    let Ok(mut file) = tokio::fs::File::open(&path).await else {
        return not_found();
    };
    let Ok(info) = file.metadata().await else {
        return not_found();
    };
    let Ok(tag) = etag(&path, &mut file, &info).await else {
        return not_found();
    };
    let immutable = selected.starts_with("assets/") && HASHED_ASSET.is_match(selected);
    let mut reply = empty(StatusCode::OK);
    let cache = if immutable {
        "public, max-age=31536000, immutable"
    } else {
        "no-cache"
    };
    header(reply.headers_mut(), "cache-control", cache);
    header(reply.headers_mut(), "etag", &tag);
    if vary {
        header(reply.headers_mut(), "vary", "Accept-Encoding");
    }
    if let Some(policy) = active_csp {
        header(
            reply.headers_mut(),
            policy.header_name(),
            &policy.header_value(None),
        );
    }
    if request
        .headers()
        .get_all("if-none-match")
        .iter()
        .filter_map(|v| v.to_str().ok())
        .any(|v| {
            v.split(',')
                .map(str::trim)
                .any(|value| value == "*" || value.strip_prefix("W/").unwrap_or(value) == tag)
        })
    {
        *reply.status_mut() = StatusCode::NOT_MODIFIED;
        return reply;
    }
    if !encoding.is_empty() {
        header(reply.headers_mut(), "content-encoding", encoding);
    }
    header(reply.headers_mut(), "content-type", media.essence_str());
    header(reply.headers_mut(), "accept-ranges", "bytes");
    let size = info.len();
    let mut offset = 0;
    let mut length = size;
    if let Some(range) = request.headers().get("range").and_then(|v| v.to_str().ok())
        && request
            .headers()
            .get("if-range")
            .is_none_or(|value| value == tag.as_str())
    {
        let Some((start, end)) = byte_range(range, size) else {
            *reply.status_mut() = StatusCode::RANGE_NOT_SATISFIABLE;
            reply.headers_mut().remove("content-encoding");
            header(
                reply.headers_mut(),
                "content-range",
                &format!("bytes */{size}"),
            );
            return reply;
        };
        *reply.status_mut() = StatusCode::PARTIAL_CONTENT;
        offset = start;
        length = end - start + 1;
        header(
            reply.headers_mut(),
            "content-range",
            &format!("bytes {start}-{end}/{size}"),
        );
    }
    header(reply.headers_mut(), "content-length", &length.to_string());
    if request.method() == Method::GET {
        if file.seek(io::SeekFrom::Start(offset)).await.is_err() {
            return not_found();
        }
        let stream = futures_util::StreamExt::map(ReaderStream::new(file.take(length)), |chunk| {
            chunk.map(Frame::data)
        });
        *reply.body_mut() = StreamBody::new(stream).boxed_unsync();
    }
    reply
}

/// Serves an HTML document with a fresh per-request CSPRNG nonce injected into
/// `<script>` tags (and `<style>` tags if configured). Pre-compressed `.br`/`.gz`
/// variants, ETags, conditional 304 responses, and byte ranges are bypassed so a
/// response nonce is never cached or reused across requests.
async fn serve_nonced_html(
    path: &Path,
    content_type: &str,
    method: &Method,
    policy: &FrontendCspPolicy,
) -> Reply {
    let Ok(info) = tokio::fs::metadata(path).await else {
        return not_found();
    };
    if info.len() > crate::frontend_dev::TEXT_LIMIT as u64 {
        return empty(StatusCode::INTERNAL_SERVER_ERROR);
    }
    let Ok(raw) = tokio::fs::read(path).await else {
        return not_found();
    };
    let Ok(nonce) = crate::csp::generate_nonce() else {
        return empty(StatusCode::INTERNAL_SERVER_ERROR);
    };
    let output = match String::from_utf8(raw) {
        Ok(html) => Bytes::from(crate::csp::inject_html_nonce(
            &html,
            &nonce,
            policy.needs_style_nonce(),
        )),
        Err(err) => Bytes::from(err.into_bytes()),
    };
    let mut reply = empty(StatusCode::OK);
    header(reply.headers_mut(), "cache-control", "no-store");
    header(reply.headers_mut(), "content-type", content_type);
    header(
        reply.headers_mut(),
        policy.header_name(),
        &policy.header_value(Some(&nonce)),
    );
    header(
        reply.headers_mut(),
        "content-length",
        &output.len().to_string(),
    );
    if *method == Method::GET {
        *reply.body_mut() = body(output);
    }
    reply
}

/// The ETag of the open `file` at `path`: the one remembered for its size
/// and modification time, or else a hash of its content.
async fn etag(
    path: &Path,
    file: &mut tokio::fs::File,
    info: &std::fs::Metadata,
) -> io::Result<String> {
    let stamp = info.modified().ok().map(|modified| (info.len(), modified));
    if let Some(stamp) = stamp
        && let Some(known) = ETAGS.lock().expect("etags").get(path)
        && (known.size, known.modified) == stamp
    {
        return Ok(known.tag.clone());
    }
    let mut hash = Sha256::new();
    let mut buffer = vec![0; 32 << 10];
    loop {
        let count = file.read(&mut buffer).await?;
        if count == 0 {
            break;
        }
        hash.update(&buffer[..count]);
    }
    let tag = format!("\"{}\"", crate::process::hex(&hash.finalize()));
    if let Some((size, modified)) = stamp
        && modified.elapsed().is_ok_and(|quiet| quiet >= SETTLED)
    {
        let known = Tagged {
            size,
            modified,
            tag: tag.clone(),
        };
        ETAGS.lock().expect("etags").insert(path.into(), known);
    }
    Ok(tag)
}

fn select_encoding(accept: &str, brotli: bool, gzip: bool) -> &'static str {
    let mut quality = std::collections::HashMap::new();
    for item in accept.split(',') {
        let mut parts = item.split(';').map(str::trim);
        let encoding = parts.next().unwrap_or_default().to_ascii_lowercase();
        let q = parts
            .find_map(|parameter| parameter.strip_prefix("q="))
            .map_or(1.0, |q| q.parse::<f64>().unwrap_or_default());
        quality.insert(encoding, q);
    }
    let q = |encoding| {
        *quality
            .get(encoding)
            .or_else(|| quality.get("*"))
            .unwrap_or(&0.0)
    };
    let br = if brotli { q("br") } else { 0.0 };
    let gz = if gzip { q("gzip") } else { 0.0 };
    if br > 0.0 && br >= gz {
        "br"
    } else if gz > 0.0 {
        "gzip"
    } else {
        ""
    }
}

fn byte_range(value: &str, length: u64) -> Option<(u64, u64)> {
    let (start, end) = value.strip_prefix("bytes=")?.trim().split_once('-')?;
    let last = length.checked_sub(1)?;
    if start.is_empty() {
        let suffix = end.parse::<u64>().ok()?;
        return (suffix > 0).then(|| (length.saturating_sub(suffix), last));
    }
    let start = start.parse().ok()?;
    let end = if end.is_empty() {
        last
    } else {
        last.min(end.parse().ok()?)
    };
    (start <= end).then_some((start, end))
}

fn valid_path(path: &str) -> bool {
    !path.contains(['\\', '\0'])
        && path.split('/').enumerate().all(|(index, part)| {
            !part.is_empty() && (!part.starts_with('.') || (index == 0 && part == ".well-known"))
        })
}

async fn asset(root: &Path, name: &str) -> Option<PathBuf> {
    let path = root.join(name);
    if tokio::fs::canonicalize(&path).await.ok()? != path {
        return None;
    }
    tokio::fs::metadata(&path)
        .await
        .ok()?
        .is_file()
        .then_some(path)
}

pub(crate) fn not_found() -> Reply {
    json_reply(
        StatusCode::NOT_FOUND,
        &json!({"code":"not_found","message":"endpoint not found"}),
    )
}

async fn proxy(
    upstream: &str,
    csp: Option<&FrontendCspPolicy>,
    mut request: Request<Incoming>,
) -> anyhow::Result<Reply> {
    let is_head = request.method() == Method::HEAD;
    let Some(uri) = crate::frontend_dev::upstream_uri(upstream, request.uri()) else {
        return Ok(not_found());
    };
    crate::frontend_dev::prepare(&mut request, uri);
    // Avoid upstream 304 Not Modified on HTML navigations when nonce injection
    // is active so every HTML response gets a fresh body and matching nonce.
    if csp.is_some_and(|policy| policy.nonce) && may_request_html(&request) {
        request.headers_mut().remove("if-none-match");
        request.headers_mut().remove("if-modified-since");
    }
    let upgrade = request
        .headers()
        .contains_key("upgrade")
        .then(|| hyper::upgrade::on(&mut request));
    let is_websocket = request
        .headers()
        .get("upgrade")
        .and_then(|value| value.to_str().ok())
        .is_some_and(|value| value.eq_ignore_ascii_case("websocket"));
    if upgrade.is_none() {
        strip_hop_headers(request.headers_mut());
    } else if is_websocket {
        request.headers_mut().remove("sec-websocket-extensions");
    }
    let original_host = request.headers().get("host").cloned();
    let peer = request.extensions().get::<std::net::IpAddr>().copied();
    let headers = request.headers_mut();
    strip_scenery_headers(headers);
    headers.remove("forwarded");
    headers.remove("x-forwarded-for");
    headers.remove("x-forwarded-host");
    headers.remove("x-forwarded-proto");
    if let Some(original_host) = original_host {
        headers.insert("x-forwarded-host", original_host);
    }
    if let Some(peer) = peer {
        header(headers, "x-forwarded-for", &peer.to_string());
    }
    header(headers, "x-forwarded-proto", "http");
    let mut response = crate::frontend_dev::send(request).await?;
    if response.status() == StatusCode::SWITCHING_PROTOCOLS {
        if is_websocket {
            response.headers_mut().remove("sec-websocket-extensions");
        }
        if let Some(client) = upgrade {
            let target = hyper::upgrade::on(&mut response);
            tokio::spawn(async move {
                if let (Ok(client), Ok(target)) = tokio::join!(client, target) {
                    if is_websocket {
                        proxy_ws_frames(client, target).await;
                    } else {
                        let _ = copy_bidirectional(
                            &mut TokioIo::new(client),
                            &mut TokioIo::new(target),
                        )
                        .await;
                    }
                }
            });
        }
    } else {
        strip_hop_headers(response.headers_mut());
    }
    crate::frontend_dev::response(response, csp, is_head).await
}

fn may_request_html(request: &Request<Incoming>) -> bool {
    let path = request.uri().path();
    let ext = Path::new(path)
        .extension()
        .and_then(|value| value.to_str())
        .map(str::to_ascii_lowercase);
    if matches!(ext.as_deref(), Some("html" | "htm" | "xhtml")) {
        return true;
    }
    if ext.is_some() {
        return false;
    }
    let accept = request
        .headers()
        .get("accept")
        .and_then(|value| value.to_str().ok())
        .unwrap_or_default();
    accept.is_empty() || accept.contains("text/html") || accept.contains("*/*")
}

fn strip_scenery_headers(headers: &mut hyper::HeaderMap) {
    let names: Vec<_> = headers
        .keys()
        .filter(|name| name.as_str().starts_with("x-scenery-"))
        .cloned()
        .collect();
    for name in names {
        headers.remove(name);
    }
}

async fn proxy_ws_frames(client: hyper::upgrade::Upgraded, target: hyper::upgrade::Upgraded) {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    let (mut client_read, mut client_write) = tokio::io::split(TokioIo::new(client));
    let (mut target_read, mut target_write) = tokio::io::split(TokioIo::new(target));
    let client_to_target = async {
        let _ = tokio::io::copy(&mut client_read, &mut target_write).await;
        let _ = target_write.shutdown().await;
    };
    let target_to_client = async {
        let mut fragment: Option<Vec<u8>> = None;
        loop {
            let mut head = [0u8; 2];
            if target_read.read_exact(&mut head).await.is_err() {
                break;
            }
            let fin = head[0] & 0x80 != 0;
            let rsv = head[0] & 0x70;
            let opcode = head[0] & 0x0f;
            let masked = head[1] & 0x80 != 0;
            let mut ext = [0u8; 8];
            let ext_len = match head[1] & 0x7f {
                126 => {
                    if target_read.read_exact(&mut ext[..2]).await.is_err() {
                        break;
                    }
                    2
                }
                127 => {
                    if target_read.read_exact(&mut ext).await.is_err() {
                        break;
                    }
                    8
                }
                _ => 0,
            };
            let payload_len = match ext_len {
                2 => u16::from_be_bytes([ext[0], ext[1]]) as u64,
                8 => u64::from_be_bytes(ext),
                _ => (head[1] & 0x7f) as u64,
            };
            let mut mask = [0u8; 4];
            if masked && target_read.read_exact(&mut mask).await.is_err() {
                break;
            }
            if opcode >= 0x08 {
                if write_raw_ws_frame(
                    &mut target_read,
                    &mut client_write,
                    head,
                    &ext[..ext_len],
                    masked.then_some(mask),
                    payload_len,
                )
                .await
                .is_err()
                {
                    break;
                }
                continue;
            }
            if !masked
                && rsv == 0
                && opcode == 0x01
                && payload_len <= crate::frontend_dev::TEXT_LIMIT as u64
            {
                if let Some(partial) = fragment.take()
                    && write_ws_unmasked_frame(&mut client_write, 0x01, &partial)
                        .await
                        .is_err()
                {
                    break;
                }
                let mut payload = vec![0u8; payload_len as usize];
                if target_read.read_exact(&mut payload).await.is_err() {
                    break;
                }
                if !fin {
                    fragment = Some(payload);
                    continue;
                }
                if write_rewritten_ws_text(&mut client_write, &payload)
                    .await
                    .is_err()
                {
                    break;
                }
            } else if !masked
                && rsv == 0
                && opcode == 0x00
                && let Some(mut accumulated) = fragment.take()
            {
                let remaining = (crate::frontend_dev::TEXT_LIMIT as u64)
                    .saturating_sub(accumulated.len() as u64);
                if payload_len <= remaining {
                    let mut chunk = vec![0u8; payload_len as usize];
                    if target_read.read_exact(&mut chunk).await.is_err() {
                        break;
                    }
                    accumulated.extend_from_slice(&chunk);
                    if !fin {
                        fragment = Some(accumulated);
                        continue;
                    }
                    if write_rewritten_ws_text(&mut client_write, &accumulated)
                        .await
                        .is_err()
                    {
                        break;
                    }
                } else {
                    if write_ws_unmasked_frame(&mut client_write, 0x01, &accumulated)
                        .await
                        .is_err()
                        || write_raw_ws_frame(
                            &mut target_read,
                            &mut client_write,
                            head,
                            &ext[..ext_len],
                            None,
                            payload_len,
                        )
                        .await
                        .is_err()
                    {
                        break;
                    }
                }
            } else {
                if let Some(partial) = fragment.take()
                    && write_ws_unmasked_frame(&mut client_write, 0x01, &partial)
                        .await
                        .is_err()
                {
                    break;
                }
                if write_raw_ws_frame(
                    &mut target_read,
                    &mut client_write,
                    head,
                    &ext[..ext_len],
                    masked.then_some(mask),
                    payload_len,
                )
                .await
                .is_err()
                {
                    break;
                }
            }
        }
        if let Some(partial) = fragment.take() {
            let _ = write_ws_unmasked_frame(&mut client_write, 0x01, &partial).await;
        }
        let _ = client_write.shutdown().await;
    };
    tokio::pin!(client_to_target);
    tokio::pin!(target_to_client);
    tokio::select! {
        () = &mut client_to_target => {
            let _ = tokio::time::timeout(Duration::from_secs(2), &mut target_to_client).await;
        }
        () = &mut target_to_client => {
            let _ = tokio::time::timeout(Duration::from_secs(2), &mut client_to_target).await;
        }
    }
}

async fn write_rewritten_ws_text<W: tokio::io::AsyncWrite + Unpin>(
    writer: &mut W,
    payload: &[u8],
) -> io::Result<()> {
    match std::str::from_utf8(payload).map(crate::frontend_dev::rewrite_hmr_text) {
        Ok(std::borrow::Cow::Owned(text)) => {
            write_ws_unmasked_frame(writer, 0x81, text.as_bytes()).await
        }
        _ => write_ws_unmasked_frame(writer, 0x81, payload).await,
    }
}

async fn write_raw_ws_frame<R: tokio::io::AsyncRead + Unpin, W: tokio::io::AsyncWrite + Unpin>(
    reader: &mut R,
    writer: &mut W,
    head: [u8; 2],
    ext: &[u8],
    mask: Option<[u8; 4]>,
    payload_len: u64,
) -> io::Result<()> {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    writer.write_all(&head).await?;
    if !ext.is_empty() {
        writer.write_all(ext).await?;
    }
    if let Some(mask) = mask {
        writer.write_all(&mask).await?;
    }
    let mut limited = reader.take(payload_len);
    tokio::io::copy(&mut limited, writer).await?;
    writer.flush().await
}

async fn write_ws_unmasked_frame<W: tokio::io::AsyncWrite + Unpin>(
    writer: &mut W,
    first_byte: u8,
    payload: &[u8],
) -> io::Result<()> {
    use tokio::io::AsyncWriteExt;
    writer.write_all(&[first_byte]).await?;
    match payload.len() {
        0..=125 => writer.write_all(&[payload.len() as u8]).await?,
        126..=65535 => {
            writer.write_all(&[126]).await?;
            writer
                .write_all(&(payload.len() as u16).to_be_bytes())
                .await?;
        }
        len => {
            writer.write_all(&[127]).await?;
            writer.write_all(&(len as u64).to_be_bytes()).await?;
        }
    }
    writer.write_all(payload).await?;
    writer.flush().await
}

fn strip_hop_headers(headers: &mut hyper::HeaderMap) {
    let extra: Vec<_> = headers
        .get_all("connection")
        .iter()
        .filter_map(|value| value.to_str().ok())
        .flat_map(|value| value.split(','))
        .map(|key| key.trim().to_owned())
        .collect();
    for key in extra {
        headers.remove(key);
    }
    for key in [
        "connection",
        "proxy-connection",
        "keep-alive",
        "upgrade",
        "te",
        "trailer",
        "transfer-encoding",
    ] {
        headers.remove(key);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn remembers_an_etag_for_the_size_and_time_of_its_file() -> io::Result<()> {
        let directory = tempfile::tempdir()?;
        let path = directory.path().join("app.js");
        let write = |content: &str, modified: SystemTime| {
            std::fs::write(&path, content)?;
            let file = std::fs::File::options().write(true).open(&path)?;
            file.set_modified(modified)
        };
        let tag = || async {
            let mut file = tokio::fs::File::open(&path).await?;
            let info = file.metadata().await?;
            etag(&path, &mut file, &info).await
        };
        let earlier = SystemTime::now() - Duration::from_secs(3600);
        write("first", earlier)?;
        let first = tag().await?;
        // The same size and time: the file is not read again.
        write("again", earlier)?;
        assert_eq!(tag().await?, first);
        // A new time or a new size is a new file.
        write("again", earlier + Duration::from_secs(1))?;
        let second = tag().await?;
        assert_ne!(second, first);
        write("longer content", earlier + Duration::from_secs(1))?;
        assert_ne!(tag().await?, second);
        // A file written moments ago may change again within its timestamp,
        // so it is hashed every time.
        let now = SystemTime::now();
        write("fresh", now)?;
        let fresh = tag().await?;
        write("other", now)?;
        assert_ne!(tag().await?, fresh);
        Ok(())
    }

    #[test]
    fn selects_an_available_encoding_and_validates_byte_ranges() {
        assert_eq!(select_encoding("gzip;q=0.8, br;q=0.6", true, true), "gzip");
        assert_eq!(select_encoding("*;q=0.5, gzip;q=0", true, true), "br");
        assert_eq!(select_encoding("br;q=0,gzip;q=0", true, true), "");
        assert_eq!(byte_range("bytes=1-7", 5), Some((1, 4)));
        assert_eq!(byte_range("bytes=-3", 5), Some((2, 4)));
        assert_eq!(byte_range("bytes=2-", 5), Some((2, 4)));
        assert_eq!(byte_range("bytes=5-", 5), None);
        assert_eq!(byte_range("bytes=-0", 5), None);
    }

    async fn spawn_static_frontend(
        front: Frontend,
        development: bool,
    ) -> anyhow::Result<(std::net::SocketAddr, tokio::task::JoinHandle<()>)> {
        use hyper::service::service_fn;
        use std::convert::Infallible;
        use tokio::net::TcpListener;

        let listener = TcpListener::bind("127.0.0.1:0").await?;
        let addr = listener.local_addr()?;
        let front = std::sync::Arc::new(front);
        let task = tokio::spawn(async move {
            while let Ok((socket, _)) = listener.accept().await {
                let front = front.clone();
                tokio::spawn(async move {
                    let service = service_fn(|request: Request<Incoming>| async {
                        Ok::<_, Infallible>(serve(Some(&front), development, request).await)
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service)
                        .await;
                });
            }
        });
        Ok((addr, task))
    }

    fn extract_nonce_from_csp(header_val: &str) -> String {
        header_val
            .split([' ', ';'])
            .find_map(|tok| tok.strip_prefix("'nonce-")?.strip_suffix('\''))
            .expect("CSP header must contain 'nonce-...'")
            .to_owned()
    }

    #[tokio::test]
    async fn injects_per_request_nonces_into_static_html_and_bypasses_precompressed_and_etag()
    -> anyhow::Result<()> {
        use std::collections::BTreeMap;

        let dir = tempfile::tempdir()?;
        let root = dir.path().canonicalize()?;
        let html = concat!(
            "<!doctype html><html><head>",
            "<script data-theme-bootstrap>window.__theme='dark';</script>",
            "<script type=\"module\" src=\"/assets/app-12345678.js\"></script>",
            "<script nonce=\"prebuilt-keep\" src=\"/keep.js\"></script>",
            "</head><body>ok</body></html>"
        );
        std::fs::write(root.join("index.html"), html)?;
        // Pre-compressed sidecars must be bypassed for nonced HTML, while kept for static assets.
        std::fs::write(
            root.join("index.html.br"),
            b"not-valid-brotli-must-be-bypassed",
        )?;
        std::fs::write(
            root.join("index.html.gz"),
            b"not-valid-gzip-must-be-bypassed",
        )?;
        std::fs::create_dir_all(root.join("assets"))?;
        std::fs::write(root.join("assets/app-12345678.js"), "console.log('ok');")?;
        std::fs::write(root.join("assets/app-12345678.js.gz"), b"fake-gz-asset")?;

        let csp = crate::csp::FrontendCsp {
            prod: FrontendCspPolicy {
                directives: BTreeMap::from([
                    ("default-src".into(), vec!["'self'".into()]),
                    ("script-src".into(), vec!["'self'".into()]),
                    ("frame-ancestors".into(), vec!["'none'".into()]),
                ]),
                report_only: false,
                nonce: true,
            },
            dev: Some(FrontendCspPolicy {
                directives: BTreeMap::from([
                    ("default-src".into(), vec!["'self'".into()]),
                    ("connect-src".into(), vec!["'self'".into(), "ws:".into()]),
                ]),
                report_only: true,
                nonce: true,
            }),
        };

        let (addr, server) = spawn_static_frontend(
            Frontend {
                root,
                reserved: vec!["/api".into()],
                upstream: None,
                csp: Some(csp),
            },
            false,
        )
        .await?;

        let client = reqwest::Client::builder().no_gzip().no_brotli().build()?;

        let first = client
            .get(format!("http://{addr}/dashboard"))
            .header("accept", "text/html")
            .header("accept-encoding", "br, gzip")
            .header("if-none-match", "*")
            .send()
            .await?;
        assert_eq!(first.status(), StatusCode::OK);
        assert_eq!(first.headers()["cache-control"], "no-store");
        assert!(first.headers().get("etag").is_none());
        assert!(first.headers().get("content-encoding").is_none());
        let first_csp = first.headers()["content-security-policy"]
            .to_str()?
            .to_owned();
        let first_nonce = extract_nonce_from_csp(&first_csp);
        assert!(first_csp.contains("frame-ancestors 'none'"));
        assert!(!first_csp.contains("ws:"));
        let first_body = first.text().await?;
        assert!(
            first_body.contains(&format!(
                "<script nonce=\"{first_nonce}\" data-theme-bootstrap>"
            )),
            "{first_body}"
        );
        assert!(
            first_body.contains(&format!(
                "<script nonce=\"{first_nonce}\" type=\"module\" src=\"/assets/app-12345678.js\">"
            )),
            "{first_body}"
        );
        assert!(
            first_body.contains("<script nonce=\"prebuilt-keep\" src=\"/keep.js\">"),
            "{first_body}"
        );

        let second = client
            .get(format!("http://{addr}/"))
            .header("accept-encoding", "br, gzip")
            .send()
            .await?;
        assert_eq!(second.status(), StatusCode::OK);
        let second_nonce =
            extract_nonce_from_csp(second.headers()["content-security-policy"].to_str()?);
        assert_ne!(
            first_nonce, second_nonce,
            "each HTML request must receive a fresh nonce"
        );

        // HEAD returns headers and non-zero content-length with empty body.
        let head = client.head(format!("http://{addr}/")).send().await?;
        assert_eq!(head.status(), StatusCode::OK);
        assert_eq!(head.headers()["cache-control"], "no-store");
        assert!(head.headers().get("content-security-policy").is_some());
        assert!(
            head.headers()["content-length"]
                .to_str()?
                .parse::<usize>()?
                > html.len()
        );
        assert!(head.bytes().await?.is_empty());

        // Non-HTML hashed static assets still serve pre-compressed variant, ETag, and immutable cache.
        let asset_resp = client
            .get(format!("http://{addr}/assets/app-12345678.js"))
            .header("accept-encoding", "gzip")
            .send()
            .await?;
        assert_eq!(asset_resp.status(), StatusCode::OK);
        assert_eq!(asset_resp.headers()["content-encoding"], "gzip");
        assert_eq!(
            asset_resp.headers()["cache-control"],
            "public, max-age=31536000, immutable"
        );
        assert!(asset_resp.headers().get("etag").is_some());
        assert!(
            asset_resp
                .headers()
                .get("content-security-policy")
                .is_none()
        );
        assert_eq!(asset_resp.bytes().await?.as_ref(), b"fake-gz-asset");

        server.abort();
        Ok(())
    }

    #[tokio::test]
    async fn static_non_nonce_report_only_csp_preserves_etag_and_304() -> anyhow::Result<()> {
        use std::collections::BTreeMap;

        let dir = tempfile::tempdir()?;
        let root = dir.path().canonicalize()?;
        std::fs::write(root.join("index.html"), "<html><body>static</body></html>")?;

        let csp = crate::csp::FrontendCsp {
            prod: FrontendCspPolicy {
                directives: BTreeMap::from([("default-src".into(), vec!["'self'".into()])]),
                report_only: true,
                nonce: false,
            },
            dev: None,
        };
        let (addr, server) = spawn_static_frontend(
            Frontend {
                root,
                reserved: vec![],
                upstream: None,
                csp: Some(csp),
            },
            false,
        )
        .await?;

        let client = reqwest::Client::new();
        let first = client.get(format!("http://{addr}/")).send().await?;
        assert_eq!(first.status(), StatusCode::OK);
        assert_eq!(
            first.headers()["content-security-policy-report-only"],
            "default-src 'self'"
        );
        assert!(first.headers().get("content-security-policy").is_none());
        let tag = first.headers()["etag"].to_str()?.to_owned();

        let revalidated = client
            .get(format!("http://{addr}/"))
            .header("if-none-match", &tag)
            .send()
            .await?;
        assert_eq!(revalidated.status(), StatusCode::NOT_MODIFIED);
        assert_eq!(
            revalidated.headers()["content-security-policy-report-only"],
            "default-src 'self'"
        );

        server.abort();
        Ok(())
    }
}
