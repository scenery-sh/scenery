use std::convert::Infallible;
use std::io::Write;
use std::path::PathBuf;

use anyhow::Result;
use bytes::Bytes;
use flate2::{Compression, write::GzEncoder};
use http_body_util::combinators::UnsyncBoxBody;
use http_body_util::{BodyExt, Full, Limited, StreamBody};
use hyper::body::{Frame, Incoming};
use hyper::client::conn::http2::{Builder as Http2ClientBuilder, SendRequest};
use hyper::header::{AUTHORIZATION, CONTENT_TYPE};
use hyper::{Method, Request, Response, StatusCode};
use hyper_util::rt::{TokioExecutor, TokioIo};
use scenery_wire::Delivery;
use tokio::net::UnixStream;
use tokio::sync::Mutex;

pub(crate) type Body = Full<Bytes>;
type WorkerRequestBody = UnsyncBoxBody<Bytes, Infallible>;

/// Keep the shared worker HTTP/2 connection window at the RFC 9113 maximum so
/// backpressured streamed responses are bounded only by their per-stream
/// windows and cannot starve unrelated RPCs on the same worker connection.
const WORKER_CONNECTION_WINDOW_SIZE: u32 = (1 << 31) - 1;
const WORKER_STREAM_WINDOW_SIZE: u32 = 2 << 20;

pub(crate) struct Client {
    socket: PathBuf,
    authorization: String,
    sender: Mutex<Option<SendRequest<WorkerRequestBody>>>,
}

impl Client {
    pub(crate) fn new(socket: PathBuf, token: &str) -> Self {
        Self {
            socket,
            authorization: format!("Bearer {token}"),
            sender: Mutex::new(None),
        }
    }

    pub(crate) async fn request(
        &self,
        method: Method,
        path: &str,
        data: Vec<u8>,
    ) -> Result<Response<Incoming>> {
        self.exchange(method, path, data)
            .await
            .map_err(|(_, error)| error)
    }

    pub(crate) async fn exchange(
        &self,
        method: Method,
        path: &str,
        data: Vec<u8>,
    ) -> std::result::Result<Response<Incoming>, (Delivery, anyhow::Error)> {
        self.exchange_body(
            method,
            path,
            "application/json",
            &[],
            Full::new(Bytes::from(data)).boxed_unsync(),
        )
        .await
    }

    /// Streams multiple pre-buffered `Bytes` chunks over Worker ABI without
    /// concatenating them into a second heap allocation.
    pub(crate) async fn exchange_chunks(
        &self,
        method: Method,
        path: &str,
        content_type: &str,
        extra_headers: &[(&str, &str)],
        chunks: Vec<Bytes>,
    ) -> std::result::Result<Response<Incoming>, (Delivery, anyhow::Error)> {
        let stream = futures_util::stream::iter(
            chunks
                .into_iter()
                .filter(|c| !c.is_empty())
                .map(|chunk| Ok::<_, Infallible>(Frame::data(chunk))),
        );
        self.exchange_body(
            method,
            path,
            content_type,
            extra_headers,
            StreamBody::new(stream).boxed_unsync(),
        )
        .await
    }

    async fn exchange_body(
        &self,
        method: Method,
        path: &str,
        content_type: &str,
        extra_headers: &[(&str, &str)],
        body: WorkerRequestBody,
    ) -> std::result::Result<Response<Incoming>, (Delivery, anyhow::Error)> {
        let mut builder = Request::builder()
            .method(method)
            .uri(format!("http://worker{path}"))
            .header(AUTHORIZATION, &self.authorization)
            .header(CONTENT_TYPE, content_type);
        for (name, value) in extra_headers {
            builder = builder.header(*name, *value);
        }
        let request = builder
            .body(body)
            .map_err(|error| (Delivery::NotSent, error.into()))?;
        let mut pool = self.sender.lock().await;
        if pool.as_ref().is_none_or(SendRequest::is_closed) {
            let stream = UnixStream::connect(&self.socket)
                .await
                .map_err(|error| (Delivery::NotSent, error.into()))?;
            let mut builder = Http2ClientBuilder::new(TokioExecutor::new());
            builder
                .initial_connection_window_size(WORKER_CONNECTION_WINDOW_SIZE)
                .initial_stream_window_size(WORKER_STREAM_WINDOW_SIZE);
            let (sender, connection) = builder
                .handshake(TokioIo::new(stream))
                .await
                .map_err(|error| (Delivery::NotSent, error.into()))?;
            tokio::spawn(connection);
            *pool = Some(sender);
        }
        let mut sender = pool.as_ref().expect("connection initialized").clone();
        drop(pool);
        sender
            .ready()
            .await
            .map_err(|error| (Delivery::NotSent, error.into()))?;
        sender.try_send_request(request).await.map_err(|mut error| {
            let delivery = if error.take_message().is_some() {
                Delivery::NotSent
            } else {
                Delivery::Unknown
            };
            (delivery, anyhow::anyhow!("{}", error.error()))
        })
    }
}

/// Decides what an `accept` error means for its listener. Running out of
/// descriptors, or a connection that was reset while it waited in the queue,
/// says nothing about the listener: the loop pauses briefly and goes on.
/// Only an error of the listening socket itself ends it.
pub(crate) async fn accept_failed(error: std::io::Error) -> std::io::Result<()> {
    use std::time::{Duration, Instant};
    static REPORTED: std::sync::Mutex<Option<Instant>> = std::sync::Mutex::new(None);
    if matches!(
        error.raw_os_error(),
        Some(libc::EBADF | libc::EINVAL | libc::ENOTSOCK | libc::EOPNOTSUPP)
    ) {
        return Err(error);
    }
    {
        let mut reported = REPORTED.lock().expect("accept log");
        if reported.is_none_or(|at| at.elapsed() >= Duration::from_secs(1)) {
            eprintln!("could not accept a connection: {error}");
            *reported = Some(Instant::now());
        }
    }
    tokio::time::sleep(Duration::from_millis(50)).await;
    Ok(())
}

#[derive(Debug)]
pub(crate) struct BodyTooLarge;

impl std::fmt::Display for BodyTooLarge {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("body exceeds configured byte limit")
    }
}

impl std::error::Error for BodyTooLarge {}

pub(crate) async fn read(body: Incoming, limit: usize) -> Result<Bytes> {
    Limited::new(body, limit)
        .collect()
        .await
        .map(|body| body.to_bytes())
        .map_err(|error| {
            if error
                .downcast_ref::<http_body_util::LengthLimitError>()
                .is_some()
            {
                anyhow::Error::new(BodyTooLarge)
            } else {
                anyhow::anyhow!("{error}")
            }
        })
}

/// Reads a whole request body and then lifts the connection's read
/// deadline, which bounds the upload and not the work that follows it.
pub(crate) async fn read_request(request: Request<Incoming>, limit: usize) -> Result<Bytes> {
    let (parts, body) = request.into_parts();
    let result = read(body, limit).await;
    if result.is_ok() {
        crate::http_timeout::request_body_finished(&parts.extensions);
    }
    result
}

pub(crate) fn response(status: StatusCode, bytes: impl Into<Bytes>) -> Response<Body> {
    let mut response = Response::new(Full::new(bytes.into()));
    *response.status_mut() = status;
    response
}

pub(crate) async fn read_response(
    mut response: reqwest::Response,
    limit: usize,
) -> Result<Vec<u8>> {
    let mut bytes = Vec::new();
    while let Some(chunk) = response.chunk().await? {
        anyhow::ensure!(
            chunk.len() <= limit - bytes.len(),
            "response limit exceeded"
        );
        bytes.extend_from_slice(&chunk);
    }
    Ok(bytes)
}

pub(crate) struct ScopedBody {
    state: std::sync::Arc<std::sync::Mutex<ScopedBodyState>>,
    watch: tokio::task::JoinHandle<()>,
}

struct ScopedBodyState {
    inner: Option<crate::host::Body>,
    waker: Option<std::task::Waker>,
    ended: bool,
}

impl ScopedBody {
    pub(crate) fn boxed(
        inner: crate::host::Body,
        cancel: tokio_util::sync::CancellationToken,
        deadline: tokio::time::Instant,
    ) -> crate::host::Body {
        let state = std::sync::Arc::new(std::sync::Mutex::new(ScopedBodyState {
            inner: Some(inner),
            waker: None,
            ended: false,
        }));
        let watcher = state.clone();
        let watch = tokio::spawn(async move {
            crate::abi::cancelled(cancel, deadline).await;
            let (dropped, waker) = {
                let mut state = watcher.lock().expect("scoped body");
                state.ended = true;
                (state.inner.take(), state.waker.take())
            };
            drop(dropped);
            if let Some(waker) = waker {
                waker.wake();
            }
        });
        BodyExt::boxed_unsync(Self { state, watch })
    }
}

impl Drop for ScopedBody {
    fn drop(&mut self) {
        self.watch.abort();
        let dropped = self.state.lock().expect("scoped body").inner.take();
        drop(dropped);
    }
}

impl hyper::body::Body for ScopedBody {
    type Data = Bytes;
    type Error = std::io::Error;

    fn poll_frame(
        self: std::pin::Pin<&mut Self>,
        cx: &mut std::task::Context<'_>,
    ) -> std::task::Poll<Option<Result<hyper::body::Frame<Bytes>, std::io::Error>>> {
        let mut guard = self.state.lock().expect("scoped body");
        if guard.ended {
            return std::task::Poll::Ready(Some(Err(std::io::Error::other(
                "capability scope ended",
            ))));
        }
        if guard.inner.is_none() {
            return std::task::Poll::Ready(None);
        }
        guard.waker = Some(cx.waker().clone());
        let inner = guard.inner.as_mut().expect("checked body");
        let result = std::pin::Pin::new(inner).poll_frame(cx);
        if matches!(result, std::task::Poll::Ready(None | Some(Err(_)))) {
            let dropped = guard.inner.take();
            drop(guard);
            drop(dropped);
        }
        result
    }

    fn size_hint(&self) -> hyper::body::SizeHint {
        self.state
            .lock()
            .expect("scoped body")
            .inner
            .as_ref()
            .map_or_else(hyper::body::SizeHint::default, hyper::body::Body::size_hint)
    }
}

pub(crate) struct GzipStream<B> {
    inner: B,
    encoder: Option<GzEncoder<Vec<u8>>>,
    pending_trailers: Option<hyper::body::Frame<Bytes>>,
    finished: bool,
}

impl<B> GzipStream<B> {
    pub(crate) fn new(inner: B) -> Self {
        Self {
            inner,
            encoder: Some(GzEncoder::new(Vec::new(), Compression::default())),
            pending_trailers: None,
            finished: false,
        }
    }
}

impl<B: hyper::body::Body<Data = Bytes> + Unpin> hyper::body::Body for GzipStream<B>
where
    B::Error: Into<std::io::Error>,
{
    type Data = Bytes;
    type Error = std::io::Error;

    fn poll_frame(
        self: std::pin::Pin<&mut Self>,
        cx: &mut std::task::Context<'_>,
    ) -> std::task::Poll<Option<std::io::Result<hyper::body::Frame<Bytes>>>> {
        use std::task::Poll::{Pending, Ready};
        let this = self.get_mut();
        if let Some(trailers) = this.pending_trailers.take() {
            this.finished = true;
            return Ready(Some(Ok(trailers)));
        }
        if this.finished {
            return Ready(None);
        }
        loop {
            match std::pin::Pin::new(&mut this.inner).poll_frame(cx) {
                Pending => return Pending,
                Ready(Some(Ok(frame))) => {
                    if let Some(data) = frame.data_ref() {
                        if data.is_empty() {
                            continue;
                        }
                        let Some(encoder) = this.encoder.as_mut() else {
                            this.finished = true;
                            return Ready(None);
                        };
                        if let Err(error) = encoder.write_all(data) {
                            this.finished = true;
                            return Ready(Some(Err(error)));
                        }
                        let out = std::mem::take(encoder.get_mut());
                        if !out.is_empty() {
                            return Ready(Some(Ok(hyper::body::Frame::data(Bytes::from(out)))));
                        }
                    } else if frame.is_trailers() {
                        if let Some(encoder) = this.encoder.take() {
                            match encoder.finish() {
                                Ok(out) if !out.is_empty() => {
                                    this.pending_trailers = Some(frame);
                                    return Ready(Some(Ok(hyper::body::Frame::data(Bytes::from(
                                        out,
                                    )))));
                                }
                                Err(error) => {
                                    this.finished = true;
                                    return Ready(Some(Err(error)));
                                }
                                Ok(_) => {}
                            }
                        }
                        this.finished = true;
                        return Ready(Some(Ok(frame)));
                    }
                }
                Ready(Some(Err(error))) => {
                    this.finished = true;
                    this.encoder = None;
                    return Ready(Some(Err(error.into())));
                }
                Ready(None) => {
                    this.finished = true;
                    let Some(encoder) = this.encoder.take() else {
                        return Ready(None);
                    };
                    return Ready(match encoder.finish() {
                        Ok(out) if !out.is_empty() => {
                            Some(Ok(hyper::body::Frame::data(Bytes::from(out))))
                        }
                        Ok(_) => return Ready(None),
                        Err(error) => Some(Err(error)),
                    });
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn accept_errors_end_a_listener_only_when_its_socket_is_broken() {
        // Descriptor exhaustion and a connection reset in the accept queue
        // used to stop the whole host.
        for transient in [
            libc::EMFILE,
            libc::ENFILE,
            libc::ECONNABORTED,
            libc::ENOBUFS,
        ] {
            let started = std::time::Instant::now();
            assert!(
                accept_failed(std::io::Error::from_raw_os_error(transient))
                    .await
                    .is_ok()
            );
            assert!(
                started.elapsed() >= std::time::Duration::from_millis(40),
                "a failing accept must not spin"
            );
        }
        for fatal in [libc::EBADF, libc::EINVAL, libc::ENOTSOCK] {
            let error = accept_failed(std::io::Error::from_raw_os_error(fatal)).await;
            assert_eq!(error.unwrap_err().raw_os_error(), Some(fatal));
        }
    }

    #[tokio::test]
    async fn stalled_downloads_do_not_block_other_responses_on_same_worker() -> Result<()> {
        use std::convert::Infallible;
        use std::sync::Arc;
        use std::sync::atomic::{AtomicUsize, Ordering};
        use std::time::Duration;
        use tokio::net::UnixListener;

        let dir = tempfile::Builder::new()
            .prefix("h2-window-")
            .tempdir_in("/tmp")?;
        let socket_path = dir.path().join("worker.sock");
        let listener = UnixListener::bind(&socket_path)?;
        let sent_chunks = Arc::new(AtomicUsize::new(0));
        let sent_chunks_server = sent_chunks.clone();

        struct ChannelBody {
            rx: tokio::sync::mpsc::Receiver<Bytes>,
        }
        impl hyper::body::Body for ChannelBody {
            type Data = Bytes;
            type Error = std::io::Error;

            fn poll_frame(
                mut self: std::pin::Pin<&mut Self>,
                cx: &mut std::task::Context<'_>,
            ) -> std::task::Poll<Option<std::result::Result<hyper::body::Frame<Self::Data>, Self::Error>>>
            {
                self.rx
                    .poll_recv(cx)
                    .map(|chunk| chunk.map(|bytes| Ok(hyper::body::Frame::data(bytes))))
            }
        }

        let server = tokio::spawn(async move {
            let Ok((socket, _)) = listener.accept().await else {
                return;
            };
            let service = hyper::service::service_fn(move |req: Request<Incoming>| {
                let sent_chunks = sent_chunks_server.clone();
                async move {
                    if req.uri().path() == "/ping" {
                        return Ok::<_, Infallible>(Response::new(
                            Full::new(Bytes::from_static(b"pong"))
                                .map_err(std::io::Error::other)
                                .boxed_unsync(),
                        ));
                    }
                    // Stream 3 MiB in 64 KiB chunks; with unread client bodies,
                    // each stream fills its 2 MiB stream window.
                    let (tx, rx) = tokio::sync::mpsc::channel::<Bytes>(4);
                    tokio::spawn(async move {
                        let chunk = Bytes::from(vec![b'x'; 64 << 10]);
                        for _ in 0..48 {
                            if tx.send(chunk.clone()).await.is_err() {
                                break;
                            }
                            sent_chunks.fetch_add(1, Ordering::Relaxed);
                        }
                    });
                    Ok::<_, Infallible>(Response::new(ChannelBody { rx }.boxed_unsync()))
                }
            });
            let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                .serve_connection(TokioIo::new(socket), service)
                .await;
        });

        let client = Client::new(socket_path, "secret");
        // Hold 4 unread large downloads open (4 * 2 MiB = 8 MiB > hyper's old 5 MiB connection window).
        let mut stalled = Vec::new();
        for _ in 0..4 {
            let reply = client.request(Method::GET, "/stream", Vec::new()).await?;
            assert_eq!(reply.status(), StatusCode::OK);
            stalled.push(reply);
        }
        // Wait until the server has pushed > 6 MiB (96 * 64 KiB) into the stalled streams.
        tokio::time::timeout(Duration::from_secs(2), async {
            while sent_chunks.load(Ordering::Relaxed) < 96 {
                tokio::time::sleep(Duration::from_millis(5)).await;
            }
        })
        .await?;

        // An unrelated RPC on the same worker connection must complete promptly.
        let ping = tokio::time::timeout(
            Duration::from_secs(1),
            client.request(Method::GET, "/ping", Vec::new()),
        )
        .await??;
        assert_eq!(ping.status(), StatusCode::OK);
        let body = tokio::time::timeout(Duration::from_secs(1), read(ping.into_body(), 64))
            .await??;
        assert_eq!(&body[..], b"pong");

        drop(stalled);
        server.abort();
        Ok(())
    }
}
