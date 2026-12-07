use std::collections::{BTreeSet, HashMap, VecDeque};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use bytes::Bytes;
use futures_util::stream;
use http_body_util::{BodyExt, StreamBody};
use hyper::StatusCode;
use hyper::body::Frame;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use tokio::sync::broadcast;
use tokio::time::{Interval, MissedTickBehavior, interval};
use tokio_util::sync::CancellationToken;

use crate::host::{Call, Fault, Host, Reply, empty, header};

const MAX_SNAPSHOTS: usize = 4096;
const BROADCAST_CAPACITY: usize = 256;
const KEEPALIVE_INTERVAL: Duration = Duration::from_secs(15);

#[derive(Clone, Debug, Serialize, Deserialize)]
pub(crate) struct JobProgressEvent {
    pub execution_id: String,
    pub service: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub tenant_id: String,
    pub state: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub stage: String,
    pub progress: f64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub meta: Option<Value>,
}

impl JobProgressEvent {
    pub(crate) fn is_terminal(&self) -> bool {
        matches!(self.state.as_str(), "succeeded" | "failed" | "canceled")
    }
}

#[derive(Clone, Debug, Serialize)]
pub(crate) struct TenantEvent {
    pub event_id: String,
    pub event: String,
    pub tenant_id: String,
    pub payload: Value,
}

#[derive(Clone)]
pub(crate) struct LiveHub {
    inner: Arc<LiveHubInner>,
}

struct LiveHubInner {
    jobs_tx: broadcast::Sender<JobProgressEvent>,
    events_tx: broadcast::Sender<TenantEvent>,
    job_snapshots: Mutex<JobSnapshotStore>,
}

struct JobSnapshotStore {
    entries: HashMap<String, JobProgressEvent>,
    order: VecDeque<String>,
}

impl JobSnapshotStore {
    fn new() -> Self {
        Self {
            entries: HashMap::new(),
            order: VecDeque::new(),
        }
    }

    fn insert(&mut self, event: JobProgressEvent) {
        let id = event.execution_id.clone();
        if !self.entries.contains_key(&id) {
            if self.order.len() >= MAX_SNAPSHOTS
                && let Some(oldest) = self.order.pop_front()
            {
                self.entries.remove(&oldest);
            }
            self.order.push_back(id.clone());
        }
        self.entries.insert(id, event);
    }

    fn get(&self, id: &str) -> Option<JobProgressEvent> {
        self.entries.get(id).cloned()
    }
}

impl LiveHub {
    pub(crate) fn new() -> Self {
        let (jobs_tx, _) = broadcast::channel(BROADCAST_CAPACITY);
        let (events_tx, _) = broadcast::channel(BROADCAST_CAPACITY);
        Self {
            inner: Arc::new(LiveHubInner {
                jobs_tx,
                events_tx,
                job_snapshots: Mutex::new(JobSnapshotStore::new()),
            }),
        }
    }

    pub(crate) fn publish_job(&self, event: JobProgressEvent) {
        self.inner
            .job_snapshots
            .lock()
            .expect("live hub snapshot lock")
            .insert(event.clone());
        let _ = self.inner.jobs_tx.send(event);
    }

    pub(crate) fn latest_job(&self, execution_id: &str) -> Option<JobProgressEvent> {
        self.inner
            .job_snapshots
            .lock()
            .expect("live hub snapshot lock")
            .get(execution_id)
    }

    pub(crate) fn subscribe_jobs(&self) -> broadcast::Receiver<JobProgressEvent> {
        self.inner.jobs_tx.subscribe()
    }

    pub(crate) fn publish_tenant_event(&self, event: TenantEvent) {
        if event.tenant_id.is_empty() {
            return;
        }
        let _ = self.inner.events_tx.send(event);
    }

    pub(crate) fn subscribe_events(&self) -> broadcast::Receiver<TenantEvent> {
        self.inner.events_tx.subscribe()
    }
}

fn format_sse_frame(event_name: &str, data: &Value) -> Bytes {
    let payload = serde_json::to_string(data).unwrap_or_else(|_| "{}".into());
    Bytes::from(format!("event: {event_name}\ndata: {payload}\n\n"))
}

/// Serves `GET /_live/jobs/{execution_id}` as an authenticated, tenant-scoped
/// Server-Sent Events stream reporting durable job progress and terminal state.
pub(crate) async fn serve_job_sse(
    host: &Host,
    call: &Call,
    execution_id: &str,
) -> Result<Reply, Fault> {
    let principal = call
        .principal
        .as_ref()
        .ok_or_else(|| Fault::new(401, "unauthenticated", "authentication is required"))?;
    let execution_id = execution_id.trim();
    if execution_id.is_empty() || execution_id.len() > 128 {
        return Err(Fault::invalid());
    }

    let rx = host.live_hub.subscribe_jobs();
    let mut initial = host.live_hub.latest_job(execution_id);

    // Check database for authoritative ownership and current state if not in
    // memory or to verify tenant ownership strictly.
    if let Ok(client) = host.engine.connection().await
        && let Ok(Some(row)) = client
            .query_opt(
                "SELECT service, state, memo_json FROM scenery.durable_jobs WHERE id = $1 LIMIT 1",
                &[&execution_id],
            )
            .await
    {
        let service: String = row.get(0);
        let state: String = row.get(1);
        let memo: Value = row.get(2);
        let owner_tenant = memo["tenant_id"].as_str().unwrap_or_default();
        if !owner_tenant.is_empty() && owner_tenant != principal.tenant {
            return Err(Fault::new(404, "not_found", "execution not found"));
        }
        if initial.is_none() || matches!(state.as_str(), "succeeded" | "failed" | "canceled") {
            initial = Some(JobProgressEvent {
                execution_id: execution_id.to_owned(),
                service,
                tenant_id: owner_tenant.to_owned(),
                state,
                stage: initial.as_ref().map(|e| e.stage.clone()).unwrap_or_default(),
                progress: initial.as_ref().map(|e| e.progress).unwrap_or(0.0),
                meta: initial.and_then(|e| e.meta),
            });
        }
    } else if let Some(ref snap) = initial
        && !snap.tenant_id.is_empty()
        && snap.tenant_id != principal.tenant
    {
        return Err(Fault::new(404, "not_found", "execution not found"));
    }

    let mut reply = empty(StatusCode::OK);
    header(reply.headers_mut(), "content-type", "text/event-stream; charset=utf-8");
    header(reply.headers_mut(), "cache-control", "no-store");
    header(reply.headers_mut(), "x-accel-buffering", "no");

    let stream = job_sse_stream(
        execution_id.to_owned(),
        principal.tenant.clone(),
        initial,
        rx,
        host.stop.clone(),
    );
    *reply.body_mut() = StreamBody::new(stream).boxed_unsync();
    Ok(reply)
}

/// Serves `GET /_live/events[?events=a,b]` as an authenticated, tenant-scoped
/// SSE stream of domain events for reactive client invalidations.
pub(crate) fn serve_events_sse(
    host: &Host,
    call: &Call,
    raw_query: Option<&str>,
) -> Result<Reply, Fault> {
    let principal = call
        .principal
        .as_ref()
        .ok_or_else(|| Fault::new(401, "unauthenticated", "authentication is required"))?;
    let mut filter = BTreeSet::new();
    if let Some(q) = raw_query {
        let pairs = crate::values::query_pairs(Some(q));
        if let Some(values) = pairs.get("events") {
            for entry in values {
                for name in entry.split(',').map(str::trim).filter(|s| !s.is_empty()) {
                    filter.insert(name.to_owned());
                }
            }
        }
    }
    let rx = host.live_hub.subscribe_events();
    let mut reply = empty(StatusCode::OK);
    header(reply.headers_mut(), "content-type", "text/event-stream; charset=utf-8");
    header(reply.headers_mut(), "cache-control", "no-store");
    header(reply.headers_mut(), "x-accel-buffering", "no");

    let stream = event_sse_stream(principal.tenant.clone(), filter, rx, host.stop.clone());
    *reply.body_mut() = StreamBody::new(stream).boxed_unsync();
    Ok(reply)
}

struct JobSseState {
    execution_id: String,
    tenant_id: String,
    initial: Option<JobProgressEvent>,
    rx: broadcast::Receiver<JobProgressEvent>,
    stop: CancellationToken,
    keepalive: Interval,
    done: bool,
}

fn job_sse_stream(
    execution_id: String,
    tenant_id: String,
    initial: Option<JobProgressEvent>,
    rx: broadcast::Receiver<JobProgressEvent>,
    stop: CancellationToken,
) -> impl futures_util::Stream<Item = Result<Frame<Bytes>, std::io::Error>> {
    let mut keepalive = interval(KEEPALIVE_INTERVAL);
    keepalive.set_missed_tick_behavior(MissedTickBehavior::Skip);
    let state = JobSseState {
        execution_id,
        tenant_id,
        initial,
        rx,
        stop,
        keepalive,
        done: false,
    };
    stream::unfold(state, |mut st| async move {
        if st.done || st.stop.is_cancelled() {
            return None;
        }
        if let Some(event) = st.initial.take() {
            if event.is_terminal() {
                st.done = true;
            }
            let frame = format_sse_frame("progress", &json!(event));
            return Some((Ok(Frame::data(frame)), st));
        }
        loop {
            tokio::select! {
                biased;
                () = st.stop.cancelled() => return None,
                msg = st.rx.recv() => match msg {
                    Ok(event) => {
                        if event.execution_id != st.execution_id {
                            continue;
                        }
                        if !event.tenant_id.is_empty() && event.tenant_id != st.tenant_id {
                            continue;
                        }
                        if event.is_terminal() {
                            st.done = true;
                        }
                        let frame = format_sse_frame("progress", &json!(event));
                        return Some((Ok(Frame::data(frame)), st));
                    }
                    Err(broadcast::error::RecvError::Lagged(_)) => continue,
                    Err(broadcast::error::RecvError::Closed) => return None,
                },
                _ = st.keepalive.tick() => {
                    return Some((Ok(Frame::data(Bytes::from_static(b": keepalive\n\n"))), st));
                }
            }
        }
    })
}

struct EventSseState {
    tenant_id: String,
    filter: BTreeSet<String>,
    rx: broadcast::Receiver<TenantEvent>,
    stop: CancellationToken,
    keepalive: Interval,
    sent_ready: bool,
}

fn event_sse_stream(
    tenant_id: String,
    filter: BTreeSet<String>,
    rx: broadcast::Receiver<TenantEvent>,
    stop: CancellationToken,
) -> impl futures_util::Stream<Item = Result<Frame<Bytes>, std::io::Error>> {
    let mut keepalive = interval(KEEPALIVE_INTERVAL);
    keepalive.set_missed_tick_behavior(MissedTickBehavior::Skip);
    let state = EventSseState {
        tenant_id,
        filter,
        rx,
        stop,
        keepalive,
        sent_ready: false,
    };
    stream::unfold(state, |mut st| async move {
        if st.stop.is_cancelled() {
            return None;
        }
        if !st.sent_ready {
            st.sent_ready = true;
            return Some((Ok(Frame::data(Bytes::from_static(b": connected\n\n"))), st));
        }
        loop {
            tokio::select! {
                biased;
                () = st.stop.cancelled() => return None,
                msg = st.rx.recv() => match msg {
                    Ok(event) => {
                        if event.tenant_id != st.tenant_id {
                            continue;
                        }
                        if !st.filter.is_empty() && !st.filter.contains(&event.event) {
                            continue;
                        }
                        let frame = format_sse_frame(
                            &event.event,
                            &json!({
                                "event_id": event.event_id,
                                "event": event.event,
                                "payload": event.payload,
                            }),
                        );
                        return Some((Ok(Frame::data(frame)), st));
                    }
                    Err(broadcast::error::RecvError::Lagged(_)) => continue,
                    Err(broadcast::error::RecvError::Closed) => return None,
                },
                _ = st.keepalive.tick() => {
                    return Some((Ok(Frame::data(Bytes::from_static(b": keepalive\n\n"))), st));
                }
            }
        }
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use futures_util::StreamExt;

    #[tokio::test]
    async fn job_sse_replays_snapshot_and_completes_on_terminal_event() {
        let hub = LiveHub::new();
        let rx = hub.subscribe_jobs();
        let stop = CancellationToken::new();

        hub.publish_job(JobProgressEvent {
            execution_id: "job-1".into(),
            service: "designs".into(),
            tenant_id: "tenant-a".into(),
            state: "running".into(),
            stage: "optical".into(),
            progress: 0.4,
            meta: Some(json!({"panels": 1200})),
        });

        let stream = job_sse_stream(
            "job-1".into(),
            "tenant-a".into(),
            hub.latest_job("job-1"),
            rx,
            stop.clone(),
        );
        tokio::pin!(stream);
        let first = stream.next().await.unwrap().unwrap().into_data().unwrap();
        let first_text = std::str::from_utf8(&first).unwrap();
        assert!(first_text.contains("event: progress"));
        assert!(first_text.contains("\"stage\":\"optical\""));

        hub.publish_job(JobProgressEvent {
            execution_id: "job-1".into(),
            service: "designs".into(),
            tenant_id: "tenant-b".into(),
            state: "running".into(),
            stage: "spoofed".into(),
            progress: 0.9,
            meta: None,
        });
        hub.publish_job(JobProgressEvent {
            execution_id: "job-1".into(),
            service: "designs".into(),
            tenant_id: "tenant-a".into(),
            state: "succeeded".into(),
            stage: "done".into(),
            progress: 1.0,
            meta: None,
        });

        let mut saw_succeeded = false;
        while let Some(Ok(frame)) = stream.next().await {
            let data = frame.into_data().unwrap();
            let text = std::str::from_utf8(&data).unwrap();
            assert!(!text.contains("spoofed"));
            if text.contains("\"state\":\"succeeded\"") {
                saw_succeeded = true;
            }
        }
        assert!(saw_succeeded);
    }

    #[tokio::test]
    async fn event_sse_filters_by_tenant_and_event_name() {
        let hub = LiveHub::new();
        let rx = hub.subscribe_events();
        let stop = CancellationToken::new();
        let filter = BTreeSet::from(["project.updated".to_owned()]);
        let stream = event_sse_stream("tenant-a".into(), filter, rx, stop.clone());
        tokio::pin!(stream);

        let conn = stream.next().await.unwrap().unwrap().into_data().unwrap();
        assert_eq!(conn, Bytes::from_static(b": connected\n\n"));

        hub.publish_tenant_event(TenantEvent {
            event_id: "e1".into(),
            event: "project.updated".into(),
            tenant_id: "tenant-b".into(),
            payload: json!({"id": "other"}),
        });
        hub.publish_tenant_event(TenantEvent {
            event_id: "e2".into(),
            event: "design.deleted".into(),
            tenant_id: "tenant-a".into(),
            payload: json!({"id": "ignored"}),
        });
        hub.publish_tenant_event(TenantEvent {
            event_id: "e3".into(),
            event: "project.updated".into(),
            tenant_id: "tenant-a".into(),
            payload: json!({"id": "mine"}),
        });

        let frame = stream.next().await.unwrap().unwrap().into_data().unwrap();
        let text = std::str::from_utf8(&frame).unwrap();
        assert!(text.contains("event: project.updated"));
        assert!(text.contains("\"id\":\"mine\""));
        stop.cancel();
    }
}
