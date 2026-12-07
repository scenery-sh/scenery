use std::borrow::Cow;
use std::io;
use std::sync::LazyLock;
use std::time::Duration;

use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use bytes::Bytes;
use hyper::{Request, Response, Uri, Version, body::Incoming};
use hyper_util::client::legacy::{Client, connect::HttpConnector};
use hyper_util::rt::{TokioExecutor, TokioTimer};
use percent_encoding::percent_decode_str;
use regex::{Captures, Regex};

use crate::csp::FrontendCspPolicy;
use crate::host::{Reply, body, header};

const VITE_FS: &str = "/@fs/";
const ASSET_PATH: &str = "/@files/";
const ESCAPE: &str = "~";
pub(crate) const TEXT_LIMIT: usize = 32 << 20;

/// How long an unused connection to the development server is kept. Node
/// closes an idle connection after five seconds; staying well below that
/// keeps a request from meeting a connection its server is closing.
const IDLE: Duration = Duration::from_secs(2);

static ASSET: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r#"/@fs/[^"'\x60<>\s\\)?,;#]+"#).expect("Vite filesystem URL"));
static SCENERY_WORD: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"(?i)scenery").expect("scenery pattern"));

/// Connections to the development server, kept alive between requests. A
/// page load asks it for a thousand modules or more, and a connection for
/// each costs a handshake and leaves a socket in TIME_WAIT.
static UPSTREAM: LazyLock<Client<HttpConnector, Incoming>> = LazyLock::new(|| {
    Client::builder(TokioExecutor::new())
        .pool_idle_timeout(IDLE)
        .pool_timer(TokioTimer::new())
        .build_http()
});

fn forbidden(value: &str) -> bool {
    percent_decode_str(value)
        .decode_utf8_lossy()
        .to_ascii_lowercase()
        .contains("scenery")
}

fn rewrite(source: &str) -> Cow<'_, str> {
    ASSET.replace_all(source, |matched: &Captures<'_>| {
        let url = &matched[0];
        if !forbidden(url) {
            return url.to_owned();
        }
        let path = &url[VITE_FS.len()..];
        let encoded = path
            .split('/')
            .map(|segment| {
                if forbidden(segment) || segment.starts_with(ESCAPE) {
                    format!("{ESCAPE}{}", URL_SAFE_NO_PAD.encode(segment))
                } else {
                    segment.to_owned()
                }
            })
            .collect::<Vec<_>>()
            .join("/");
        format!("{ASSET_PATH}{encoded}")
    })
}

fn scrub_error_text(source: &str) -> Cow<'_, str> {
    match rewrite(source) {
        Cow::Borrowed(text) => SCENERY_WORD.replace_all(text, "application"),
        Cow::Owned(text) => match SCENERY_WORD.replace_all(&text, "application") {
            Cow::Borrowed(_) => Cow::Owned(text),
            Cow::Owned(cleaned) => Cow::Owned(cleaned),
        },
    }
}

pub(crate) fn rewrite_hmr_text(source: &str) -> Cow<'_, str> {
    let is_error = match serde_json::from_str::<serde_json::Value>(source) {
        Ok(value) => value.get("type").and_then(|v| v.as_str()) == Some("error"),
        Err(_) => true,
    };
    if is_error {
        scrub_error_text(source)
    } else {
        rewrite(source)
    }
}

/// The address of `uri` on the development server at `upstream`.
pub(crate) fn upstream_uri(upstream: &str, uri: &Uri) -> Option<Uri> {
    let absolute = |target: &str| {
        Uri::builder()
            .scheme("http")
            .authority(upstream)
            .path_and_query(target)
            .build()
            .ok()
    };
    let Some(path) = uri.path().strip_prefix(ASSET_PATH) else {
        return absolute(uri.path_and_query().map_or("/", |target| target.as_str()));
    };
    let mut target = VITE_FS.to_owned();
    for (index, segment) in path.split('/').enumerate() {
        if index != 0 {
            target.push('/');
        }
        let decoded = if let Some(escaped) = segment.strip_prefix(ESCAPE) {
            String::from_utf8(URL_SAFE_NO_PAD.decode(escaped).ok()?).ok()?
        } else {
            segment.to_owned()
        };
        let file = percent_decode_str(&decoded).decode_utf8().ok()?;
        if file.contains(['/', '\\', '?', '#', '\0']) || matches!(file.as_ref(), ".." | ".") {
            return None;
        }
        target.push_str(&decoded);
    }
    if let Some(query) = uri.query() {
        target.push('?');
        target.push_str(query);
    }
    absolute(&target)
}

pub(crate) fn prepare(request: &mut Request<Incoming>, uri: Uri) {
    *request.uri_mut() = uri;
    // The kept connections speak HTTP/1.1, whatever the caller spoke.
    *request.version_mut() = Version::HTTP_11;
    request.headers_mut().remove("accept-encoding");
}

/// Sends a prepared request over a kept connection to its server.
pub(crate) async fn send(request: Request<Incoming>) -> anyhow::Result<Response<Incoming>> {
    Ok(UPSTREAM.request(request).await?)
}

/// Attaches the frontend CSP header to a non-2xx error HTML response without
/// injecting nonces into its body. When nonce mode is enabled, a fresh unused
/// nonce is placed in the header alongside `Cache-Control: no-store` so any
/// reflected or untrusted `<script>` tags in the error page remain blocked.
fn attach_error_html_csp(
    parts: &mut hyper::http::response::Parts,
    policy: &FrontendCspPolicy,
) -> anyhow::Result<()> {
    if policy.nonce {
        parts.headers.remove("etag");
        parts.headers.remove("last-modified");
        header(&mut parts.headers, "cache-control", "no-store");
        let nonce = crate::csp::generate_nonce()?;
        crate::csp::attach_host_authored_csp(
            &mut parts.headers,
            &mut parts.extensions,
            policy,
            Some(&nonce),
        );
    } else {
        crate::csp::attach_host_authored_csp(
            &mut parts.headers,
            &mut parts.extensions,
            policy,
            None,
        );
    }
    Ok(())
}

pub(crate) async fn response(
    upstream: Response<Incoming>,
    csp: Option<&FrontendCspPolicy>,
    is_head: bool,
) -> anyhow::Result<Reply> {
    use http_body_util::BodyExt;
    let media = upstream
        .headers()
        .get("content-type")
        .and_then(|value| value.to_str().ok())
        .map(|value| {
            value
                .split(';')
                .next()
                .unwrap_or("")
                .trim()
                .to_ascii_lowercase()
        });
    let is_xhtml = media.as_deref() == Some("application/xhtml+xml");
    let is_html = is_xhtml || media.as_deref() == Some("text/html");
    let html_csp = is_html.then_some(csp).flatten();
    let textual = media.as_deref().is_some_and(|media| {
        media != "text/event-stream"
            && (media.starts_with("text/")
                || matches!(
                    media,
                    "application/javascript"
                        | "application/x-javascript"
                        | "application/json"
                        | "application/xhtml+xml"
                        | "image/svg+xml"
                )
                || media.ends_with("+json"))
    });
    let status = upstream.status();
    let bodyless_status = status.is_informational()
        || status == hyper::StatusCode::NO_CONTENT
        || status == hyper::StatusCode::NOT_MODIFIED;
    let is_error = !bodyless_status
        && (!status.is_success() || media.as_deref() == Some("application/problem+json"));
    let (mut parts, payload) = upstream.into_parts();
    let has_scenery_bytes = |raw: &[u8]| {
        raw.windows(7)
            .any(|window| window.eq_ignore_ascii_case(b"scenery"))
            || forbidden(&String::from_utf8_lossy(raw))
    };
    let leaked_headers: Vec<_> = parts
        .headers
        .iter()
        .filter(|(name, value)| {
            has_scenery_bytes(name.as_str().as_bytes()) || has_scenery_bytes(value.as_bytes())
        })
        .map(|(name, _)| name.clone())
        .collect();
    for name in leaked_headers {
        parts.headers.remove(&name);
    }
    if html_csp.is_some() {
        parts.headers.remove("content-security-policy");
        parts.headers.remove("content-security-policy-report-only");
    }
    if is_head {
        if let Some(policy) = html_csp {
            if policy.nonce {
                parts.headers.remove("etag");
                parts.headers.remove("last-modified");
                parts.headers.remove("content-length");
                parts.headers.remove("content-encoding");
                header(&mut parts.headers, "cache-control", "no-store");
                let nonce = crate::csp::generate_nonce()?;
                crate::csp::attach_host_authored_csp(
                    &mut parts.headers,
                    &mut parts.extensions,
                    policy,
                    Some(&nonce),
                );
            } else {
                crate::csp::attach_host_authored_csp(
                    &mut parts.headers,
                    &mut parts.extensions,
                    policy,
                    None,
                );
            }
        }
        return Ok(Reply::from_parts(parts, body(Bytes::new())));
    }
    if bodyless_status {
        if status == hyper::StatusCode::NOT_MODIFIED
            && csp.is_some_and(|policy| policy.nonce)
            && (is_html || media.is_none())
        {
            anyhow::bail!("refusing 304 Not Modified response when CSP nonce injection is enabled");
        }
        if let Some(policy) = html_csp {
            if policy.nonce {
                parts.headers.remove("etag");
                parts.headers.remove("last-modified");
                header(&mut parts.headers, "cache-control", "no-store");
                let nonce = crate::csp::generate_nonce()?;
                crate::csp::attach_host_authored_csp(
                    &mut parts.headers,
                    &mut parts.extensions,
                    policy,
                    Some(&nonce),
                );
            } else {
                crate::csp::attach_host_authored_csp(
                    &mut parts.headers,
                    &mut parts.extensions,
                    policy,
                    None,
                );
            }
        }
        return Ok(Reply::from_parts(parts, body(Bytes::new())));
    }
    let encoding_headers: Vec<_> = parts.headers.get_all("content-encoding").iter().collect();
    let content_encoding = match encoding_headers.as_slice() {
        [] => None,
        [single] => single
            .to_str()
            .ok()
            .map(|value| value.trim().to_ascii_lowercase()),
        _ => Some("multiple".to_owned()),
    };
    let has_content_encoding = !encoding_headers.is_empty()
        && content_encoding.as_deref() != Some("")
        && content_encoding.as_deref() != Some("identity");
    let has_content_range = parts.headers.contains_key("content-range");
    let is_partial = status == hyper::StatusCode::PARTIAL_CONTENT || has_content_range;
    if is_error && has_content_encoding {
        parts.headers.remove("content-encoding");
        parts.headers.remove("content-length");
        parts.headers.insert(
            "content-type",
            hyper::header::HeaderValue::from_static("text/plain; charset=utf-8"),
        );
        if let Some(policy) = html_csp {
            attach_error_html_csp(&mut parts, policy)?;
        }
        return Ok(Reply::from_parts(
            parts,
            body(Bytes::from_static(b"upstream error")),
        ));
    }
    // Automatic `<script>`/`<style>` nonce injection is scoped strictly to
    // trusted `2xx` Vite dev shell HTML responses — never non-2xx error bodies.
    let inject_nonced_html =
        status.is_success() && !is_error && html_csp.is_some_and(|policy| policy.nonce);
    if inject_nonced_html {
        if is_partial {
            anyhow::bail!("refusing partial HTML response when CSP nonce injection is enabled");
        }
        if has_content_encoding && content_encoding.as_deref() != Some("gzip") {
            anyhow::bail!(
                "refusing unsupported content-encoding for HTML response when CSP nonce injection is enabled"
            );
        }
    }
    let decompress_gzip_html = inject_nonced_html && content_encoding.as_deref() == Some("gzip");
    if !is_error && !decompress_gzip_html && (!textual || has_content_encoding || is_partial) {
        if let Some(policy) = html_csp {
            crate::csp::attach_host_authored_csp(
                &mut parts.headers,
                &mut parts.extensions,
                policy,
                None,
            );
        }
        return Ok(Reply::from_parts(
            parts,
            payload.map_err(io::Error::other).boxed_unsync(),
        ));
    }
    let raw_bytes = crate::transport::read(payload, TEXT_LIMIT).await?;
    let bytes = if decompress_gzip_html {
        use std::io::Read;
        let decoder = flate2::read::GzDecoder::new(raw_bytes.as_ref());
        let mut decoded = Vec::new();
        decoder
            .take((TEXT_LIMIT + 1) as u64)
            .read_to_end(&mut decoded)?;
        if decoded.len() > TEXT_LIMIT {
            anyhow::bail!("decompressed upstream HTML exceeds limit");
        }
        parts.headers.remove("content-encoding");
        parts.headers.remove("content-length");
        Bytes::from(decoded)
    } else {
        raw_bytes
    };
    let mut output = match std::str::from_utf8(&bytes) {
        Ok(text) => match if is_error {
            scrub_error_text(text)
        } else {
            rewrite(text)
        } {
            Cow::Owned(output) => {
                parts.headers.remove("content-length");
                Bytes::from(output)
            }
            Cow::Borrowed(_) => bytes,
        },
        Err(_) if is_error => {
            let lossy = String::from_utf8_lossy(&bytes);
            if SCENERY_WORD.is_match(&lossy) {
                parts.headers.remove("content-length");
                Bytes::from(scrub_error_text(&lossy).into_owned())
            } else {
                bytes
            }
        }
        Err(_) => bytes,
    };
    if let Some(policy) = html_csp {
        if inject_nonced_html {
            let Ok(text) = std::str::from_utf8(&output) else {
                anyhow::bail!(
                    "refusing non-UTF-8 HTML response when CSP nonce injection is enabled"
                );
            };
            let nonce = crate::csp::generate_nonce()?;
            output = Bytes::from(crate::csp::inject_html_nonce(
                text,
                &nonce,
                policy.needs_style_nonce(),
                is_xhtml,
            ));
            parts.headers.remove("etag");
            parts.headers.remove("last-modified");
            header(&mut parts.headers, "cache-control", "no-store");
            header(
                &mut parts.headers,
                "content-length",
                &output.len().to_string(),
            );
            crate::csp::attach_host_authored_csp(
                &mut parts.headers,
                &mut parts.extensions,
                policy,
                Some(&nonce),
            );
        } else if is_error {
            attach_error_html_csp(&mut parts, policy)?;
        } else {
            crate::csp::attach_host_authored_csp(
                &mut parts.headers,
                &mut parts.extensions,
                policy,
                None,
            );
        }
    }
    Ok(Reply::from_parts(parts, body(output)))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn maps_vite_urls_in_modules_and_stylesheets_back_to_the_original_path() {
        let font = "/@fs/Users/dev/scenery-work/node_modules/font/index.css";
        let generated = "/@fs/Users/dev/project/.scenery/gen/typescript/client.ts";
        let source = format!(r#"import "{font}"; @import url('{generated}?direct');"#);
        let neutral = rewrite(&source);
        assert!(!forbidden(&neutral));
        for (expected, got) in [font, &format!("{generated}?direct")]
            .iter()
            .zip(neutral.split(['"', '\'']).skip(1).step_by(2))
        {
            assert_eq!(
                upstream_uri("127.0.0.1:5173", &got.parse().unwrap())
                    .unwrap()
                    .to_string(),
                format!("http://127.0.0.1:5173{expected}")
            );
        }
        assert!(
            upstream_uri("127.0.0.1:5173", &"/@files/~/..%2fsecret".parse().unwrap()).is_none()
        );
    }

    #[tokio::test]
    async fn proxies_the_aliased_module_css_and_font_with_the_original_host() -> anyhow::Result<()>
    {
        use hyper::{Method, StatusCode, service::service_fn};
        use hyper_util::rt::TokioIo;
        use std::convert::Infallible;
        use tokio::net::TcpListener;

        let vite = TcpListener::bind("127.0.0.1:0").await?;
        let host = TcpListener::bind("127.0.0.1:0").await?;
        let front_address = host.local_addr()?;
        let front = crate::plan::Frontend {
            root: "/unused".into(),
            reserved: vec!["/api".into()],
            upstream: Some(vite.local_addr()?.to_string()),
            csp: None,
        };
        let connections = std::sync::Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let accepted = connections.clone();
        let vite = tokio::spawn(async move {
            while let Ok((socket, _)) = vite.accept().await {
                accepted.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
                tokio::spawn(async move {
                    let service = service_fn(|mut request: Request<Incoming>| async move {
                        assert_eq!(request.headers()["host"], front_address.to_string());
                        assert_eq!(
                            request.headers()["x-forwarded-host"],
                            front_address.to_string()
                        );
                        if request.uri().path() == "/hmr" {
                            // The module reload socket: echo what arrives.
                            let socket = hyper::upgrade::on(&mut request);
                            tokio::spawn(async move {
                                let mut socket = TokioIo::new(socket.await.expect("upgrade"));
                                let (mut reader, mut writer) = tokio::io::split(&mut socket);
                                let _ = tokio::io::copy(&mut reader, &mut writer).await;
                            });
                            let mut response =
                                crate::transport::response(StatusCode::SWITCHING_PROTOCOLS, "");
                            crate::host::header(response.headers_mut(), "connection", "upgrade");
                            crate::host::header(response.headers_mut(), "upgrade", "hmr");
                            return Ok(response);
                        }
                        let path = request.uri().path();
                        let (media, content) = match path {
                            "/src/main.tsx" => (
                                "application/javascript",
                                r#"import "/@fs/overlay/.scenery/font/index.css?direct";"#,
                            ),
                            "/@fs/overlay/.scenery/font/index.css" => {
                                assert_eq!(request.uri().query(), Some("direct"));
                                (
                                    "text/css",
                                    r#"@font-face { src: url("/@fs/overlay/.scenery/font/text.woff2"); }"#,
                                )
                            }
                            "/@fs/overlay/.scenery/font/text.woff2" => {
                                ("font/woff2", "binary-font")
                            }
                            _ => panic!("unexpected Vite path {path}"),
                        };
                        let mut response = crate::transport::response(StatusCode::OK, content);
                        crate::host::header(response.headers_mut(), "content-type", media);
                        Ok::<_, Infallible>(response)
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service)
                        .with_upgrades()
                        .await;
                });
            }
        });
        let proxy = tokio::spawn(async move {
            let front = std::sync::Arc::new(front);
            while let Ok((socket, _)) = host.accept().await {
                let front = front.clone();
                tokio::spawn(async move {
                    let service = service_fn(|request: Request<Incoming>| async {
                        assert_eq!(*request.method(), Method::GET);
                        Ok::<_, Infallible>(
                            crate::frontend::serve(Some(&front), true, request).await,
                        )
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service)
                        .with_upgrades()
                        .await;
                });
            }
        });
        let http = reqwest::Client::new();
        let get = |url: &str| http.get(format!("http://{front_address}{url}"));
        let module = get("/src/main.tsx")
            .send()
            .await?
            .error_for_status()?
            .text()
            .await?;
        let css = get(module.split('"').nth(1).expect("stylesheet URL"))
            .send()
            .await?
            .error_for_status()?
            .text()
            .await?;
        assert!(!forbidden(&module));
        assert!(!forbidden(&css));
        let response = get(css.split('"').nth(1).expect("font URL"))
            .send()
            .await?
            .error_for_status()?;
        assert_eq!(response.headers()["content-type"], "font/woff2");
        assert_eq!(response.text().await?, "binary-font");
        // Each of the three requests used to open a connection of its own.
        assert_eq!(connections.load(std::sync::atomic::Ordering::Relaxed), 1);
        // An upgrade still reaches the development server and carries data.
        let response = get("/hmr")
            .header("connection", "upgrade")
            .header("upgrade", "hmr")
            .send()
            .await?;
        assert_eq!(response.status(), StatusCode::SWITCHING_PROTOCOLS);
        let mut socket = response.upgrade().await?;
        tokio::io::AsyncWriteExt::write_all(&mut socket, b"ping").await?;
        let mut echo = [0; 4];
        tokio::io::AsyncReadExt::read_exact(&mut socket, &mut echo).await?;
        assert_eq!(&echo, b"ping");
        vite.abort();
        proxy.abort();
        Ok(())
    }

    #[tokio::test]
    async fn rewrites_errors_svg_problem_json_and_websocket_hmr_frames() -> anyhow::Result<()> {
        use hyper::service::service_fn;
        use hyper::{Method, StatusCode};
        use hyper_util::rt::TokioIo;
        use std::convert::Infallible;
        use tokio::io::{AsyncReadExt, AsyncWriteExt};
        use tokio::net::TcpListener;

        let upstream = TcpListener::bind("127.0.0.1:0").await?;
        let upstream_address = upstream.local_addr()?.to_string();
        let host = TcpListener::bind("127.0.0.1:0").await?;
        let front_address = host.local_addr()?;
        let front = crate::plan::Frontend {
            root: "/unused".into(),
            reserved: vec!["/api".into()],
            upstream: Some(upstream_address),
            csp: None,
        };
        let (ws_closed_tx, ws_closed_rx) = tokio::sync::oneshot::channel::<()>();
        let ws_closed_tx = std::sync::Arc::new(std::sync::Mutex::new(Some(ws_closed_tx)));
        let upstream_task = tokio::spawn(async move {
            while let Ok((socket, _)) = upstream.accept().await {
                let ws_closed_tx = ws_closed_tx.clone();
                tokio::spawn(async move {
                    let service = service_fn(move |request: Request<Incoming>| {
                        let ws_closed_tx = ws_closed_tx.clone();
                        async move {
                            assert!(
                                request
                                    .headers()
                                    .keys()
                                    .all(|k| !k.as_str().starts_with("x-scenery-"))
                            );
                            let upgrade = request
                                .headers()
                                .get("upgrade")
                                .and_then(|v| v.to_str().ok())
                                .is_some_and(|v| v.eq_ignore_ascii_case("websocket"));
                            if upgrade {
                                assert!(
                                    !request.headers().contains_key("sec-websocket-extensions")
                                );
                                let upgrade = hyper::upgrade::on(request);
                                tokio::spawn(async move {
                                    let upgraded = upgrade.await.unwrap();
                                    let mut io = TokioIo::new(upgraded);
                                    // Send fragmented text frame interleaved with ping before closing.
                                    let part1 = br#"{"type":"error","err":{"file":"/@fs/repo/.sce"#;
                                    let part2 = br#"nery/src/App.tsx","message":"Scenery error"}}"#;
                                    let mut f1 = vec![0x01, part1.len() as u8];
                                    f1.extend_from_slice(part1);
                                    let ping = [0x89, 0x00];
                                    let mut f2 = vec![0x80, part2.len() as u8];
                                    f2.extend_from_slice(part2);
                                    io.write_all(&f1).await.unwrap();
                                    io.write_all(&ping).await.unwrap();
                                    io.write_all(&f2).await.unwrap();
                                    io.flush().await.unwrap();
                                    // Wait for client half-close EOF via proxy shutdown.
                                    let mut drain = [0u8; 8];
                                    while io.read(&mut drain).await.unwrap_or(0) > 0 {}
                                    if let Some(tx) = ws_closed_tx.lock().unwrap().take() {
                                        let _ = tx.send(());
                                    }
                                });
                                let mut response =
                                    crate::transport::response(StatusCode::SWITCHING_PROTOCOLS, "");
                                crate::host::header(
                                    response.headers_mut(),
                                    "connection",
                                    "upgrade",
                                );
                                crate::host::header(response.headers_mut(), "upgrade", "websocket");
                                return Ok::<_, Infallible>(response);
                            }
                            let (status, media, content) = match request.uri().path() {
                                "/error" => (
                                    StatusCode::INTERNAL_SERVER_ERROR,
                                    "application/problem+json",
                                    r#"{"detail":"Scenery fault at /@fs/repo/.scenery/x.ts"}"#,
                                ),
                                "/ok-problem" => (
                                    StatusCode::OK,
                                    "application/problem+json",
                                    r#"{"detail":"Scenery fault"}"#,
                                ),
                                "/module.js" => (
                                    StatusCode::OK,
                                    "application/javascript",
                                    r#"import Logo from "/src/components/SceneryLogo.tsx"; import "/@fs/repo/.scenery/gen/client.ts"; fetch("/api/scenery-report");"#,
                                ),
                                "/icon.svg" => (
                                    StatusCode::OK,
                                    "image/svg+xml",
                                    r#"<svg><title>Scenery</title><use href="/@fs/repo/.scenery/sprite.svg#a"/></svg>"#,
                                ),
                                "/events" => (StatusCode::OK, "text/event-stream", "data: ok\n\n"),
                                "/plain-500" => (
                                    StatusCode::INTERNAL_SERVER_ERROR,
                                    "",
                                    "Scenery internal error at /.scenery/x",
                                ),
                                "/gzip-500" => (
                                    StatusCode::BAD_GATEWAY,
                                    "text/plain",
                                    "Scenery encoded body",
                                ),
                                "/not-modified" => (StatusCode::NOT_MODIFIED, "", ""),
                                "/redirect-302" => (
                                    StatusCode::FOUND,
                                    "text/plain",
                                    "Redirecting from Scenery gateway to /.scenery/login",
                                ),
                                "/range-unsatisfiable" => (
                                    StatusCode::RANGE_NOT_SATISFIABLE,
                                    "text/plain",
                                    "Scenery range error",
                                ),
                                path => panic!("unexpected path {path}"),
                            };
                            let mut response = crate::transport::response(status, content);
                            if !media.is_empty() {
                                crate::host::header(response.headers_mut(), "content-type", media);
                            }
                            if request.uri().path() == "/plain-500" {
                                crate::host::header(
                                    response.headers_mut(),
                                    "x-scenery-debug",
                                    "leak",
                                );
                                response.headers_mut().insert(
                                    "x-debug-raw",
                                    hyper::header::HeaderValue::from_bytes(b"Scenery\xe9leak")
                                        .unwrap(),
                                );
                            }
                            if matches!(request.uri().path(), "/gzip-500" | "/not-modified") {
                                crate::host::header(
                                    response.headers_mut(),
                                    "content-encoding",
                                    "gzip",
                                );
                            }
                            if request.uri().path() == "/range-unsatisfiable" {
                                crate::host::header(
                                    response.headers_mut(),
                                    "content-range",
                                    "bytes */1024",
                                );
                            }
                            if request.uri().path() == "/redirect-302" {
                                crate::host::header(response.headers_mut(), "location", "/login");
                            }
                            Ok::<_, Infallible>(response)
                        }
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service)
                        .with_upgrades()
                        .await;
                });
            }
        });
        let proxy = tokio::spawn(async move {
            let front = std::sync::Arc::new(front);
            while let Ok((socket, _)) = host.accept().await {
                let front = front.clone();
                tokio::spawn(async move {
                    let service = service_fn(|request: Request<Incoming>| async {
                        assert_eq!(*request.method(), Method::GET);
                        Ok::<_, Infallible>(
                            crate::frontend::serve(Some(&front), true, request).await,
                        )
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service)
                        .with_upgrades()
                        .await;
                });
            }
        });

        let http = reqwest::Client::new();
        let error_resp = http
            .get(format!("http://{front_address}/error"))
            .header("x-scenery-secret", "leak")
            .send()
            .await?;
        assert_eq!(error_resp.status(), StatusCode::INTERNAL_SERVER_ERROR);
        let error_text = error_resp.text().await?;
        assert!(!forbidden(&error_text), "{error_text}");
        assert!(error_text.contains("/@files/"));
        assert!(error_text.contains("application fault"));

        let ok_problem = http
            .get(format!("http://{front_address}/ok-problem"))
            .send()
            .await?
            .error_for_status()?
            .text()
            .await?;
        assert!(!forbidden(&ok_problem), "{ok_problem}");
        assert!(ok_problem.contains("application fault"));

        let plain_500 = http
            .get(format!("http://{front_address}/plain-500"))
            .send()
            .await?;
        assert_eq!(plain_500.status(), StatusCode::INTERNAL_SERVER_ERROR);
        assert!(plain_500.headers().get("x-scenery-debug").is_none());
        assert!(plain_500.headers().get("x-debug-raw").is_none());
        let plain_500_text = plain_500.text().await?;
        assert!(!forbidden(&plain_500_text), "{plain_500_text}");
        assert!(
            plain_500_text.contains("application internal error"),
            "{plain_500_text}"
        );

        let gzip_500 = http
            .get(format!("http://{front_address}/gzip-500"))
            .send()
            .await?;
        assert_eq!(gzip_500.status(), StatusCode::BAD_GATEWAY);
        assert!(gzip_500.headers().get("content-encoding").is_none());
        let gzip_500_text = gzip_500.text().await?;
        assert!(!forbidden(&gzip_500_text), "{gzip_500_text}");
        assert_eq!(gzip_500_text, "upstream error");

        let not_mod = http
            .get(format!("http://{front_address}/not-modified"))
            .send()
            .await?;
        assert_eq!(not_mod.status(), StatusCode::NOT_MODIFIED);
        assert_eq!(not_mod.headers()["content-encoding"], "gzip");
        assert!(not_mod.bytes().await?.is_empty());

        let no_redirect = reqwest::Client::builder()
            .redirect(reqwest::redirect::Policy::none())
            .build()?;
        let redirect_302 = no_redirect
            .get(format!("http://{front_address}/redirect-302"))
            .send()
            .await?;
        assert_eq!(redirect_302.status(), StatusCode::FOUND);
        assert_eq!(redirect_302.headers()["location"], "/login");
        let redirect_text = redirect_302.text().await?;
        assert!(!forbidden(&redirect_text), "{redirect_text}");
        assert!(
            redirect_text.contains("Redirecting from application gateway"),
            "{redirect_text}"
        );

        let range_416 = http
            .get(format!("http://{front_address}/range-unsatisfiable"))
            .send()
            .await?;
        assert_eq!(range_416.status(), StatusCode::RANGE_NOT_SATISFIABLE);
        assert_eq!(range_416.headers()["content-range"], "bytes */1024");
        let range_text = range_416.text().await?;
        assert!(!forbidden(&range_text), "{range_text}");
        assert!(
            range_text.contains("application range error"),
            "{range_text}"
        );

        let svg_text = http
            .get(format!("http://{front_address}/icon.svg"))
            .send()
            .await?
            .error_for_status()?
            .text()
            .await?;
        assert!(
            !svg_text.contains("/@fs/") && !svg_text.contains(".scenery"),
            "{svg_text}"
        );
        assert!(svg_text.contains("/@files/"));
        assert!(svg_text.contains("<title>Scenery</title>"));

        let module_text = http
            .get(format!("http://{front_address}/module.js"))
            .send()
            .await?
            .error_for_status()?
            .text()
            .await?;
        assert!(
            !module_text.contains("/@fs/") && !module_text.contains(".scenery"),
            "{module_text}"
        );
        assert!(module_text.contains("/src/components/SceneryLogo.tsx"));
        assert!(module_text.contains("/api/scenery-report"));
        assert!(module_text.contains("/@files/"));

        assert_eq!(
            rewrite_hmr_text(
                r#"{"type":"update","path":"/src/SceneryLogo.tsx","dep":"/@fs/repo/.scenery/x.ts"}"#
            ),
            r#"{"type":"update","path":"/src/SceneryLogo.tsx","dep":"/@files/repo/~LnNjZW5lcnk/x.ts"}"#
        );

        let sse_resp = http
            .get(format!("http://{front_address}/events"))
            .send()
            .await?
            .error_for_status()?;
        assert_eq!(sse_resp.text().await?, "data: ok\n\n");

        let ws_resp = http
            .get(format!("http://{front_address}/hmr-ws"))
            .header("connection", "upgrade")
            .header("upgrade", "websocket")
            .header("sec-websocket-extensions", "permessage-deflate")
            .send()
            .await?;
        assert_eq!(ws_resp.status(), StatusCode::SWITCHING_PROTOCOLS);
        let mut ws = ws_resp.upgrade().await?;
        // First expect interleaved ping control frame.
        let mut ping = [0u8; 2];
        ws.read_exact(&mut ping).await?;
        assert_eq!(ping, [0x89, 0x00]);
        // Then expect reassembled and scrubbed 0x81 text frame.
        let mut head = [0u8; 2];
        ws.read_exact(&mut head).await?;
        assert_eq!(head[0], 0x81);
        let len = match head[1] & 0x7f {
            126 => {
                let mut ext = [0u8; 2];
                ws.read_exact(&mut ext).await?;
                u16::from_be_bytes(ext) as usize
            }
            n => n as usize,
        };
        let mut payload = vec![0u8; len];
        ws.read_exact(&mut payload).await?;
        let text = std::str::from_utf8(&payload)?;
        assert!(!forbidden(text), "{text}");
        assert!(text.contains("/@files/"));
        assert!(text.contains("application error"));

        drop(ws);
        tokio::time::timeout(Duration::from_secs(1), ws_closed_rx).await??;

        upstream_task.abort();
        proxy.abort();
        Ok(())
    }

    #[tokio::test]
    async fn dev_proxy_injects_nonces_into_html_and_applies_dev_csp_override() -> anyhow::Result<()>
    {
        use hyper::StatusCode;
        use hyper::service::service_fn;
        use hyper_util::rt::TokioIo;
        use std::collections::BTreeMap;
        use std::convert::Infallible;
        use tokio::net::TcpListener;

        let vite = TcpListener::bind("127.0.0.1:0").await?;
        let host = TcpListener::bind("127.0.0.1:0").await?;
        let front_address = host.local_addr()?;
        let csp = crate::csp::FrontendCsp {
            prod: FrontendCspPolicy {
                directives: BTreeMap::from([
                    ("default-src".into(), vec!["'self'".into()]),
                    ("script-src".into(), vec!["'self'".into()]),
                    ("connect-src".into(), vec!["'self'".into()]),
                ]),
                report_only: false,
                nonce: true,
            },
            dev: Some(FrontendCspPolicy {
                directives: BTreeMap::from([
                    ("default-src".into(), vec!["'self'".into()]),
                    (
                        "script-src".into(),
                        vec!["'self'".into(), "'unsafe-eval'".into()],
                    ),
                    (
                        "connect-src".into(),
                        vec!["'self'".into(), "ws:".into(), "wss:".into()],
                    ),
                ]),
                report_only: false,
                nonce: true,
            }),
        };
        let front = crate::plan::Frontend {
            root: "/unused".into(),
            reserved: vec!["/api".into()],
            upstream: Some(vite.local_addr()?.to_string()),
            csp: Some(csp),
        };

        let vite_task = tokio::spawn(async move {
            while let Ok((socket, _)) = vite.accept().await {
                tokio::spawn(async move {
                    let service = service_fn(|request: Request<Incoming>| async move {
                        let (media, body_str) = match request.uri().path() {
                            "/" => {
                                // Conditional headers should be stripped when nonce injection is active.
                                assert!(!request.headers().contains_key("if-none-match"));
                                (
                                    "text/html; charset=utf-8",
                                    concat!(
                                        "<!doctype html><html><head>",
                                        "<script type=\"module\" src=\"/@vite/client\"></script>",
                                        "<script data-theme-bootstrap>applyTheme()</script>",
                                        "<script type=\"module\">import \"/@fs/repo/.scenery/gen/client.ts\";</script>",
                                        "</head><body>dev</body></html>"
                                    ),
                                )
                            }
                            "/src/main.tsx" => ("application/javascript", "console.log('mod');"),
                            other => panic!("unexpected path {other}"),
                        };
                        let mut response = crate::transport::response(StatusCode::OK, body_str);
                        crate::host::header(response.headers_mut(), "content-type", media);
                        crate::host::header(response.headers_mut(), "etag", "\"vite-etag\"");
                        Ok::<_, Infallible>(response)
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service)
                        .await;
                });
            }
        });

        let proxy_task = tokio::spawn(async move {
            let front = std::sync::Arc::new(front);
            while let Ok((socket, _)) = host.accept().await {
                let front = front.clone();
                tokio::spawn(async move {
                    let service = service_fn(|request: Request<Incoming>| async {
                        Ok::<_, Infallible>(
                            crate::frontend::serve(Some(&front), true, request).await,
                        )
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service)
                        .await;
                });
            }
        });

        let http = reqwest::Client::new();
        let resp1 = http
            .get(format!("http://{front_address}/"))
            .header("accept", "text/html")
            .header("if-none-match", "\"vite-etag\"")
            .send()
            .await?;
        assert_eq!(resp1.status(), StatusCode::OK);
        assert_eq!(resp1.headers()["cache-control"], "no-store");
        assert!(resp1.headers().get("etag").is_none());
        let csp1 = resp1.headers()["content-security-policy"]
            .to_str()?
            .to_owned();
        assert!(csp1.contains("connect-src 'self' ws: wss:"), "{csp1}");
        assert!(csp1.contains("'unsafe-eval'"), "{csp1}");
        let nonce1 = csp1
            .split([' ', ';'])
            .find_map(|tok| tok.strip_prefix("'nonce-")?.strip_suffix('\''))
            .expect("nonce in dev CSP")
            .to_owned();
        let body1 = resp1.text().await?;
        assert!(!forbidden(&body1), "{body1}");
        assert!(body1.contains("/@files/"), "{body1}");
        assert!(
            body1.contains(&format!(
                "<script nonce=\"{nonce1}\" type=\"module\" src=\"/@vite/client\">"
            )),
            "{body1}"
        );
        assert!(
            body1.contains(&format!(
                "<script nonce=\"{nonce1}\" data-theme-bootstrap>applyTheme()</script>"
            )),
            "{body1}"
        );

        let resp2 = http.get(format!("http://{front_address}/")).send().await?;
        let csp2 = resp2.headers()["content-security-policy"]
            .to_str()?
            .to_owned();
        let nonce2 = csp2
            .split([' ', ';'])
            .find_map(|tok| tok.strip_prefix("'nonce-")?.strip_suffix('\''))
            .expect("nonce in second dev CSP");
        assert_ne!(nonce1, nonce2);

        // Non-HTML module response is not rewritten with CSP nonce headers.
        let js_resp = http
            .get(format!("http://{front_address}/src/main.tsx"))
            .send()
            .await?;
        assert_eq!(js_resp.status(), StatusCode::OK);
        assert!(js_resp.headers().get("content-security-policy").is_none());
        assert_eq!(js_resp.text().await?, "console.log('mod');");

        vite_task.abort();
        proxy_task.abort();
        Ok(())
    }

    #[tokio::test]
    async fn dev_proxy_handles_gzip_head_and_fails_closed_on_unrewritable_nonced_html()
    -> anyhow::Result<()> {
        use hyper::StatusCode;
        use hyper::service::service_fn;
        use hyper_util::rt::TokioIo;
        use std::collections::BTreeMap;
        use std::convert::Infallible;
        use tokio::net::TcpListener;

        let upstream = TcpListener::bind("127.0.0.1:0").await?;
        let host = TcpListener::bind("127.0.0.1:0").await?;
        let front_address = host.local_addr()?;
        let csp = crate::csp::FrontendCsp {
            prod: FrontendCspPolicy {
                directives: BTreeMap::from([
                    ("default-src".into(), vec!["'self'".into()]),
                    ("script-src".into(), vec!["'self'".into()]),
                ]),
                report_only: false,
                nonce: true,
            },
            dev: None,
        };
        let front = crate::plan::Frontend {
            root: "/unused".into(),
            reserved: vec!["/api".into()],
            upstream: Some(upstream.local_addr()?.to_string()),
            csp: Some(csp),
        };

        let upstream_task = tokio::spawn(async move {
            while let Ok((socket, _)) = upstream.accept().await {
                tokio::spawn(async move {
                    let service = service_fn(|request: Request<Incoming>| async move {
                        // Conditional and range headers must be stripped unconditionally
                        // on non-upgrade requests whenever nonce injection is enabled.
                        assert!(!request.headers().contains_key("if-none-match"));
                        assert!(!request.headers().contains_key("if-modified-since"));
                        assert!(!request.headers().contains_key("range"));

                        let response = match request.uri().path() {
                            "/gzip-head" => {
                                let mut resp = crate::transport::response(StatusCode::OK, "");
                                crate::host::header(
                                    resp.headers_mut(),
                                    "content-type",
                                    "text/html; charset=utf-8",
                                );
                                crate::host::header(resp.headers_mut(), "content-encoding", "gzip");
                                crate::host::header(resp.headers_mut(), "content-length", "512");
                                crate::host::header(resp.headers_mut(), "etag", "\"gz\"");
                                crate::host::header(
                                    resp.headers_mut(),
                                    "last-modified",
                                    "Mon, 01 Jan 2024 00:00:00 GMT",
                                );
                                resp
                            }
                            "/partial-html" => {
                                let mut resp = crate::transport::response(
                                    StatusCode::PARTIAL_CONTENT,
                                    "<script>x()</script>",
                                );
                                crate::host::header(
                                    resp.headers_mut(),
                                    "content-type",
                                    "text/html",
                                );
                                crate::host::header(
                                    resp.headers_mut(),
                                    "content-range",
                                    "bytes 0-19/100",
                                );
                                resp
                            }
                            "/brotli-html" => {
                                let mut resp =
                                    crate::transport::response(StatusCode::OK, "fake-brotli-bytes");
                                crate::host::header(
                                    resp.headers_mut(),
                                    "content-type",
                                    "text/html",
                                );
                                crate::host::header(resp.headers_mut(), "content-encoding", "br");
                                resp
                            }
                            "/not-modified-html" => {
                                let mut resp =
                                    crate::transport::response(StatusCode::NOT_MODIFIED, "");
                                crate::host::header(
                                    resp.headers_mut(),
                                    "content-type",
                                    "text/html",
                                );
                                resp
                            }
                            "/invalid-utf8.html" => {
                                let mut resp = hyper::Response::builder()
                                    .status(StatusCode::OK)
                                    .header("content-type", "text/html")
                                    .body(http_body_util::Full::new(Bytes::from_static(&[
                                        b'<', b's', b'c', b'r', b'i', b'p', b't', b'>', 0xff, 0xfe,
                                    ])))
                                    .unwrap();
                                crate::host::header(resp.headers_mut(), "etag", "\"raw\"");
                                resp
                            }
                            other => panic!("unexpected path {other}"),
                        };
                        Ok::<_, Infallible>(response)
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service)
                        .await;
                });
            }
        });

        let proxy_task = tokio::spawn(async move {
            let front = std::sync::Arc::new(front);
            while let Ok((socket, _)) = host.accept().await {
                let front = front.clone();
                tokio::spawn(async move {
                    let service = service_fn(|request: Request<Incoming>| async {
                        Ok::<_, Infallible>(
                            crate::frontend::serve(Some(&front), true, request).await,
                        )
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service)
                        .await;
                });
            }
        });

        let http = reqwest::Client::builder().no_gzip().no_brotli().build()?;

        // Gzip HEAD must succeed without attempting to decompress an empty body.
        let head = http
            .head(format!("http://{front_address}/gzip-head"))
            .header("if-none-match", "\"gz\"")
            .header("if-modified-since", "Mon, 01 Jan 2024 00:00:00 GMT")
            .header("range", "bytes=0-10")
            .send()
            .await?;
        assert_eq!(head.status(), StatusCode::OK);
        assert_eq!(head.headers()["cache-control"], "no-store");
        assert!(head.headers().get("etag").is_none());
        assert!(head.headers().get("last-modified").is_none());
        assert!(head.headers().get("content-encoding").is_none());
        assert!(head.headers().get("content-length").is_none());
        assert!(
            head.headers()["content-security-policy"]
                .to_str()?
                .contains("'nonce-'")
                || head.headers()["content-security-policy"]
                    .to_str()?
                    .contains("'nonce-")
        );
        assert!(head.bytes().await?.is_empty());

        // Partial 206, br-encoded, 304, and invalid-UTF-8 HTML must fail closed with 502.
        for path in [
            "/partial-html",
            "/brotli-html",
            "/not-modified-html",
            "/invalid-utf8.html",
        ] {
            let resp = http
                .get(format!("http://{front_address}{path}"))
                .header("if-none-match", "\"cached\"")
                .header("range", "bytes=0-19")
                .send()
                .await?;
            assert_eq!(
                resp.status(),
                StatusCode::BAD_GATEWAY,
                "expected 502 fail-closed for {path}"
            );
            assert!(
                resp.headers().get("content-security-policy").is_none(),
                "must not emit CSP nonce header on failed {path}"
            );
        }

        upstream_task.abort();
        proxy_task.abort();
        Ok(())
    }

    #[tokio::test]
    async fn dev_proxy_never_injects_nonces_into_error_html_and_handles_xhtml() -> anyhow::Result<()>
    {
        use hyper::StatusCode;
        use hyper::service::service_fn;
        use hyper_util::rt::TokioIo;
        use std::collections::BTreeMap;
        use std::convert::Infallible;
        use tokio::net::TcpListener;

        let upstream = TcpListener::bind("127.0.0.1:0").await?;
        let host = TcpListener::bind("127.0.0.1:0").await?;
        let front_address = host.local_addr()?;
        let csp = crate::csp::FrontendCsp {
            prod: FrontendCspPolicy {
                directives: BTreeMap::from([
                    ("default-src".into(), vec!["'self'".into()]),
                    ("script-src".into(), vec!["'self'".into()]),
                ]),
                report_only: false,
                nonce: true,
            },
            dev: None,
        };
        let front = crate::plan::Frontend {
            root: "/unused".into(),
            reserved: vec!["/api".into()],
            upstream: Some(upstream.local_addr()?.to_string()),
            csp: Some(csp),
        };

        let upstream_task = tokio::spawn(async move {
            while let Ok((socket, _)) = upstream.accept().await {
                tokio::spawn(async move {
                    let service = service_fn(|request: Request<Incoming>| async move {
                        let response = match request.uri().path() {
                            "/error-404" => {
                                let mut resp = crate::transport::response(
                                    StatusCode::NOT_FOUND,
                                    "<!doctype html><html><body><script>alert(1)</script></body></html>",
                                );
                                crate::host::header(
                                    resp.headers_mut(),
                                    "content-type",
                                    "text/html; charset=utf-8",
                                );
                                crate::host::header(
                                    resp.headers_mut(),
                                    "content-security-policy",
                                    "default-src 'unsafe-inline'",
                                );
                                crate::host::header(resp.headers_mut(), "etag", "\"err\"");
                                resp
                            }
                            "/error-500" => {
                                let mut resp = crate::transport::response(
                                    StatusCode::INTERNAL_SERVER_ERROR,
                                    "<!doctype html><html><body><script>alert(1)</script></body></html>",
                                );
                                crate::host::header(
                                    resp.headers_mut(),
                                    "content-type",
                                    "text/html; charset=utf-8",
                                );
                                resp
                            }
                            "/error-500-gzip" => {
                                let mut resp = crate::transport::response(
                                    StatusCode::INTERNAL_SERVER_ERROR,
                                    "compressed-error-payload",
                                );
                                crate::host::header(
                                    resp.headers_mut(),
                                    "content-type",
                                    "text/html; charset=utf-8",
                                );
                                crate::host::header(resp.headers_mut(), "content-encoding", "gzip");
                                resp
                            }
                            "/error-500-bad-utf8" => hyper::Response::builder()
                                .status(StatusCode::INTERNAL_SERVER_ERROR)
                                .header("content-type", "text/html; charset=utf-8")
                                .body(http_body_util::Full::new(Bytes::from_static(
                                    b"<script>alert(1)</script>\xff\xfe",
                                )))
                                .unwrap(),
                            "/xhtml" => {
                                let mut resp = crate::transport::response(
                                    StatusCode::OK,
                                    r#"<?xml version="1.0"?><html xmlns="http://www.w3.org/1999/xhtml"><head><script src="/a.js" /><script>run()</script></head></html>"#,
                                );
                                crate::host::header(
                                    resp.headers_mut(),
                                    "content-type",
                                    "application/xhtml+xml; charset=utf-8",
                                );
                                resp
                            }
                            other => panic!("unexpected path {other}"),
                        };
                        Ok::<_, Infallible>(response)
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service)
                        .await;
                });
            }
        });

        let proxy_task = tokio::spawn(async move {
            let front = std::sync::Arc::new(front);
            while let Ok((socket, _)) = host.accept().await {
                let front = front.clone();
                tokio::spawn(async move {
                    let service = service_fn(|request: Request<Incoming>| async {
                        Ok::<_, Infallible>(
                            crate::frontend::serve(Some(&front), true, request).await,
                        )
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service)
                        .await;
                });
            }
        });

        let http = reqwest::Client::builder().no_gzip().no_brotli().build()?;

        // 4xx and 5xx error HTML pages must receive the strict CSP header (with a fresh
        // unused nonce and Cache-Control: no-store) WITHOUT injecting a nonce onto `<script>`.
        for (path, expected_status) in [
            ("/error-404", StatusCode::NOT_FOUND),
            ("/error-500", StatusCode::INTERNAL_SERVER_ERROR),
        ] {
            let resp = http
                .get(format!("http://{front_address}{path}"))
                .send()
                .await?;
            assert_eq!(resp.status(), expected_status);
            assert_eq!(resp.headers()["cache-control"], "no-store");
            assert!(resp.headers().get("etag").is_none());
            let csp_val = resp.headers()["content-security-policy"]
                .to_str()?
                .to_owned();
            assert!(!csp_val.contains("'unsafe-inline'"), "{csp_val}");
            let nonce = csp_val
                .split([' ', ';'])
                .find_map(|tok| tok.strip_prefix("'nonce-")?.strip_suffix('\''))
                .expect("fresh unused nonce in error CSP")
                .to_owned();
            let body = resp.text().await?;
            assert!(
                !body.contains("nonce="),
                "error HTML must not be nonced: {body}"
            );
            assert!(
                !body.contains(&nonce),
                "error HTML must not contain CSP nonce: {body}"
            );
            assert!(body.contains("<script>alert(1)</script>"), "{body}");
        }

        // Compressed error HTML returns scrubbed plain text while still enforcing the CSP header.
        let gz_err = http
            .get(format!("http://{front_address}/error-500-gzip"))
            .send()
            .await?;
        assert_eq!(gz_err.status(), StatusCode::INTERNAL_SERVER_ERROR);
        assert_eq!(gz_err.headers()["cache-control"], "no-store");
        assert!(gz_err.headers().get("content-encoding").is_none());
        let gz_err_csp = gz_err.headers()["content-security-policy"]
            .to_str()?
            .to_owned();
        assert!(gz_err_csp.contains("'nonce-"), "{gz_err_csp}");
        assert_eq!(gz_err.text().await?, "upstream error");

        // Invalid UTF-8 error HTML returns 500 with strict CSP header and no injected nonce.
        let bad_utf8_err = http
            .get(format!("http://{front_address}/error-500-bad-utf8"))
            .send()
            .await?;
        assert_eq!(bad_utf8_err.status(), StatusCode::INTERNAL_SERVER_ERROR);
        assert_eq!(bad_utf8_err.headers()["cache-control"], "no-store");
        let bad_utf8_csp = bad_utf8_err.headers()["content-security-policy"]
            .to_str()?
            .to_owned();
        assert!(bad_utf8_csp.contains("'nonce-"), "{bad_utf8_csp}");
        let bad_utf8_bytes = bad_utf8_err.bytes().await?;
        assert!(
            bad_utf8_bytes.starts_with(b"<script>alert(1)</script>"),
            "error body should not be modified with nonce"
        );

        // 200 OK XHTML document uses XML tokenization for self-closing <script/>.
        let xhtml_resp = http
            .get(format!("http://{front_address}/xhtml"))
            .send()
            .await?;
        assert_eq!(xhtml_resp.status(), StatusCode::OK);
        let xhtml_csp = xhtml_resp.headers()["content-security-policy"]
            .to_str()?
            .to_owned();
        let xhtml_nonce = xhtml_csp
            .split([' ', ';'])
            .find_map(|tok| tok.strip_prefix("'nonce-")?.strip_suffix('\''))
            .expect("nonce in XHTML CSP")
            .to_owned();
        let xhtml_body = xhtml_resp.text().await?;
        assert!(
            xhtml_body.contains(&format!(
                r#"<script nonce="{xhtml_nonce}" src="/a.js" /><script nonce="{xhtml_nonce}">run()</script>"#
            )),
            "{xhtml_body}"
        );

        upstream_task.abort();
        proxy_task.abort();
        Ok(())
    }
}
