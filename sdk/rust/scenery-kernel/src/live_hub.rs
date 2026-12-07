use std::collections::{BTreeSet, HashMap, HashSet, VecDeque};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime};

use bytes::Bytes;
use futures_util::stream;
use http_body_util::{BodyExt, StreamBody};
use hyper::StatusCode;
use hyper::body::Frame;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use tokio::sync::{Notify, broadcast};
use tokio::time::{Interval, MissedTickBehavior, interval, sleep, timeout};
use tokio_util::sync::CancellationToken;

use crate::auth::Claims;
use crate::host::{Call, Fault, Host, Reply, empty, header};

const MAX_SNAPSHOTS: usize = 4096;
const BROADCAST_CAPACITY: usize = 256;
const KEEPALIVE_INTERVAL: Duration = Duration::from_secs(15);
const RELAY_CHANNEL: &str = "scenery_live_events";
const RELAY_QUEUE_CAPACITY: usize = 4096;
const LIVE_EVENTS_PRUNE_INTERVAL: Duration = Duration::from_secs(60);
const LIVE_EVENTS_PRUNE_BATCH: i64 = 5_000;
const LIVE_EVENTS_CATCHUP_BATCH: i64 = 500;
const LIVE_EVENTS_SAFETY_POLL: Duration = Duration::from_secs(2);
const LIVE_CURSOR_TIME_LOOKBACK: Duration = Duration::from_secs(10);
const LIVE_CURSOR_MAX_SEEN: usize = 65_536;
const MAX_STORED_META_BYTES: usize = 64 << 10;

const LIVE_EVENTS_INIT_SQL: &str = "
WITH snap AS MATERIALIZED (
    SELECT clock_timestamp() AS startup_ts,
           COALESCE(MAX(seq), 0) AS max_seq
    FROM scenery.live_events
)
SELECT snap.startup_ts,
       snap.max_seq,
       COALESCE(
           ARRAY(
               SELECT seq
               FROM scenery.live_events
               WHERE created_at >= snap.startup_ts - interval '10 seconds'
               ORDER BY seq DESC
               LIMIT $1
           ),
           ARRAY[]::bigint[]
       )
FROM snap";

const LIVE_EVENTS_CATCHUP_SQL: &str = "
SELECT seq, origin, payload, created_at
FROM scenery.live_events
WHERE created_at >= $1::timestamptz - interval '10 seconds' OR seq > $2
ORDER BY created_at ASC, seq ASC
LIMIT $3";

const LIVE_EVENTS_CATCHUP_PAGE_SQL: &str = "
SELECT seq, origin, payload, created_at
FROM scenery.live_events
WHERE (created_at >= $1::timestamptz - interval '10 seconds' OR seq > $2)
  AND (created_at, seq) > ($3::timestamptz, $4)
ORDER BY created_at ASC, seq ASC
LIMIT $5";

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", content = "data", rename_all = "snake_case")]
pub(crate) enum LiveRevocation {
    Session(String),
    Member { user_id: String, tenant_id: String },
    ApiKey(String),
}

impl LiveRevocation {
    fn matches(&self, principal: &Claims) -> bool {
        match self {
            LiveRevocation::Session(id) => !principal.session.is_empty() && principal.session == *id,
            LiveRevocation::Member { user_id, tenant_id } => {
                !principal.user.is_empty()
                    && principal.user == *user_id
                    && principal.tenant == *tenant_id
            }
            LiveRevocation::ApiKey(id) => {
                !principal.api_key_id.is_empty() && principal.api_key_id == *id
            }
        }
    }
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub(crate) struct JobProgressEvent {
    pub execution_id: String,
    pub service: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub tenant_id: String,
    pub state: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub stage: String,
    pub progress: f64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub meta: Option<Value>,
}

impl JobProgressEvent {
    pub(crate) fn is_terminal(&self) -> bool {
        matches!(self.state.as_str(), "succeeded" | "failed" | "canceled")
    }
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub(crate) struct TenantEvent {
    pub event_id: String,
    pub event: String,
    pub tenant_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub payload: Option<serde_json::Map<String, Value>>,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(tag = "kind", content = "data", rename_all = "snake_case")]
enum RelayPayload {
    Job(JobProgressEvent),
    TenantEvent(TenantEvent),
    Revocation(LiveRevocation),
}

impl RelayPayload {
    fn is_non_terminal_job(&self) -> bool {
        matches!(self, RelayPayload::Job(job) if !job.is_terminal())
    }

    fn job_execution_id(&self) -> Option<&str> {
        match self {
            RelayPayload::Job(job) => Some(job.execution_id.as_str()),
            _ => None,
        }
    }

    fn into_db_json(mut self) -> Option<Value> {
        if let RelayPayload::Job(ref mut event) = self
            && event
                .meta
                .as_ref()
                .and_then(|meta| serde_json::to_string(meta).ok())
                .is_some_and(|encoded| encoded.len() > MAX_STORED_META_BYTES)
        {
            event.meta = None;
        }
        if let RelayPayload::TenantEvent(ref mut event) = self
            && event
                .payload
                .as_ref()
                .and_then(|payload| serde_json::to_string(payload).ok())
                .is_some_and(|encoded| encoded.len() > MAX_STORED_META_BYTES)
        {
            event.payload = None;
        }
        serde_json::to_value(&self).ok()
    }
}

/// Bounded outbound queue that coalesces non-terminal job progress updates
/// under backpressure so revocations, domain events, and terminal job states
/// are never dropped on burst traffic.
struct RelayQueue {
    items: VecDeque<RelayPayload>,
    capacity: usize,
}

impl RelayQueue {
    fn new(capacity: usize) -> Self {
        Self {
            items: VecDeque::new(),
            capacity: capacity.max(1),
        }
    }

    fn push(&mut self, payload: RelayPayload) {
        if payload.is_non_terminal_job()
            && let Some(exec_id) = payload.job_execution_id()
            && let Some(existing) = self
                .items
                .iter_mut()
                .find(|entry| entry.is_non_terminal_job() && entry.job_execution_id() == Some(exec_id))
        {
            *existing = payload;
            return;
        }
        if self.items.len() >= self.capacity {
            if let Some(pos) = self.items.iter().position(RelayPayload::is_non_terminal_job) {
                self.items.remove(pos);
            } else if payload.is_non_terminal_job() {
                return;
            }
            // Revocations, terminal job states, and tenant events are preserved
            // even above the soft cap so critical signals are never lost.
        }
        self.items.push_back(payload);
    }

    fn push_front(&mut self, payload: RelayPayload) {
        self.items.push_front(payload);
    }

    fn pop_front(&mut self) -> Option<RelayPayload> {
        self.items.pop_front()
    }
}

/// Commit-safe cursor over `scenery.live_events` combining a 10-second
/// `created_at` lookback window with monotonic `last_seq` tracking and a
/// bounded seen-set ring so out-of-order PostgreSQL `BIGSERIAL` MVCC commits
/// (even lagging >64 sequence numbers behind) and reconnect gaps never drop
/// or duplicate live events.
#[derive(Default)]
struct LiveCursor {
    startup_ts: Option<SystemTime>,
    watermark: Option<SystemTime>,
    last_seq: i64,
    seen_order: VecDeque<i64>,
    seen_set: HashSet<i64>,
}

impl LiveCursor {
    fn is_initialized(&self) -> bool {
        self.startup_ts.is_some() && self.watermark.is_some()
    }

    /// Seeds the cursor at startup with the database clock timestamp, current
    /// `MAX(seq)`, and every `seq` already visible within the 10-second
    /// lookback window so pre-startup visible rows are skipped while earlier
    /// uncommitted transactions (with lower `seq`) that commit after startup
    /// are still delivered.
    fn initialize_if_needed(
        &mut self,
        startup_ts: SystemTime,
        current_max_seq: i64,
        initial_seen: &[i64],
    ) {
        if !self.is_initialized() {
            self.startup_ts = Some(startup_ts);
            self.watermark = Some(startup_ts);
            self.last_seq = current_max_seq.max(0);
            for &seq in initial_seen {
                self.record_seen(seq);
                if seq > self.last_seq {
                    self.last_seq = seq;
                }
            }
        }
    }

    fn record_seen(&mut self, seq: i64) {
        if self.seen_set.insert(seq) {
            self.seen_order.push_back(seq);
            while self.seen_order.len() > LIVE_CURSOR_MAX_SEEN {
                if let Some(oldest) = self.seen_order.pop_front() {
                    self.seen_set.remove(&oldest);
                }
            }
        }
    }

    fn watermark(&self) -> SystemTime {
        self.watermark.unwrap_or(SystemTime::UNIX_EPOCH)
    }

    fn last_seq(&self) -> i64 {
        self.last_seq
    }

    fn startup_lookback_floor(&self) -> SystemTime {
        self.startup_ts
            .unwrap_or(SystemTime::UNIX_EPOCH)
            .checked_sub(LIVE_CURSOR_TIME_LOOKBACK)
            .unwrap_or(SystemTime::UNIX_EPOCH)
    }

    #[cfg(test)]
    fn lookback_floor(&self) -> SystemTime {
        self.watermark()
            .checked_sub(LIVE_CURSOR_TIME_LOOKBACK)
            .unwrap_or(SystemTime::UNIX_EPOCH)
    }

    fn accept(&mut self, seq: i64, created_at: SystemTime) -> bool {
        if self.seen_set.contains(&seq) {
            return false;
        }
        if created_at < self.startup_lookback_floor() && seq <= self.last_seq {
            return false;
        }
        self.record_seen(seq);
        if seq > self.last_seq {
            self.last_seq = seq;
        }
        self.watermark = Some(
            self.watermark
                .map_or(created_at, |current| current.max(created_at)),
        );
        true
    }
}

#[derive(Clone)]
pub(crate) struct LiveHub {
    inner: Arc<LiveHubInner>,
}

struct LiveHubInner {
    instance_id: String,
    jobs_tx: broadcast::Sender<JobProgressEvent>,
    events_tx: broadcast::Sender<TenantEvent>,
    revocations_tx: broadcast::Sender<LiveRevocation>,
    job_snapshots: Mutex<JobSnapshotStore>,
    relay_active: AtomicBool,
    relay_queue: Mutex<RelayQueue>,
    relay_wake: Notify,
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
        let (revocations_tx, _) = broadcast::channel(BROADCAST_CAPACITY);
        let instance_id =
            crate::process::random_hex::<8>().unwrap_or_else(|_| std::process::id().to_string());
        Self {
            inner: Arc::new(LiveHubInner {
                instance_id,
                jobs_tx,
                events_tx,
                revocations_tx,
                job_snapshots: Mutex::new(JobSnapshotStore::new()),
                relay_active: AtomicBool::new(false),
                relay_queue: Mutex::new(RelayQueue::new(RELAY_QUEUE_CAPACITY)),
                relay_wake: Notify::new(),
            }),
        }
    }

    fn enqueue_relay(&self, payload: RelayPayload) {
        if !self.inner.relay_active.load(Ordering::Relaxed) {
            return;
        }
        self.inner
            .relay_queue
            .lock()
            .expect("live hub relay lock")
            .push(payload);
        self.inner.relay_wake.notify_one();
    }

    /// Applies one durable `scenery.live_events` row read from PostgreSQL.
    /// Rows emitted by this same replica (`origin == instance_id`) are ignored
    /// so local subscribers never observe duplicate events.
    fn apply_remote_payload(&self, origin: &str, raw_payload: Value) -> bool {
        if origin == self.inner.instance_id {
            return false;
        }
        let Ok(payload) = serde_json::from_value::<RelayPayload>(raw_payload) else {
            return false;
        };
        match payload {
            RelayPayload::Job(event) => self.publish_job_local(event),
            RelayPayload::TenantEvent(event) => self.publish_tenant_event_local(event),
            RelayPayload::Revocation(revocation) => self.publish_revocation_local(revocation),
        }
        true
    }

    fn publish_revocation_local(&self, revocation: LiveRevocation) {
        let _ = self.inner.revocations_tx.send(revocation);
    }

    fn publish_job_local(&self, event: JobProgressEvent) {
        self.inner
            .job_snapshots
            .lock()
            .expect("live hub snapshot lock")
            .insert(event.clone());
        let _ = self.inner.jobs_tx.send(event);
    }

    fn publish_tenant_event_local(&self, event: TenantEvent) {
        if event.tenant_id.is_empty() {
            return;
        }
        let _ = self.inner.events_tx.send(event);
    }

    pub(crate) fn revoke_session(&self, session_id: &str) {
        if !session_id.is_empty() {
            let revocation = LiveRevocation::Session(session_id.to_owned());
            self.publish_revocation_local(revocation.clone());
            self.enqueue_relay(RelayPayload::Revocation(revocation));
        }
    }

    pub(crate) fn revoke_member(&self, user_id: &str, tenant_id: &str) {
        if !user_id.is_empty() && !tenant_id.is_empty() {
            let revocation = LiveRevocation::Member {
                user_id: user_id.to_owned(),
                tenant_id: tenant_id.to_owned(),
            };
            self.publish_revocation_local(revocation.clone());
            self.enqueue_relay(RelayPayload::Revocation(revocation));
        }
    }

    pub(crate) fn revoke_api_key(&self, api_key_id: &str) {
        if !api_key_id.is_empty() {
            let revocation = LiveRevocation::ApiKey(api_key_id.to_owned());
            self.publish_revocation_local(revocation.clone());
            self.enqueue_relay(RelayPayload::Revocation(revocation));
        }
    }

    pub(crate) fn subscribe_revocations(&self) -> broadcast::Receiver<LiveRevocation> {
        self.inner.revocations_tx.subscribe()
    }

    pub(crate) fn publish_job(&self, event: JobProgressEvent) {
        self.publish_job_local(event.clone());
        self.enqueue_relay(RelayPayload::Job(event));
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
        self.publish_tenant_event_local(event.clone());
        self.enqueue_relay(RelayPayload::TenantEvent(event));
    }

    pub(crate) fn subscribe_events(&self) -> broadcast::Receiver<TenantEvent> {
        self.inner.events_tx.subscribe()
    }
}

/// Runs the cursor-backed PostgreSQL `scenery.live_events` + `LISTEN/NOTIFY`
/// relay for `LiveHub` when a host database is configured. All roles durably
/// persist local job progress, tenant events, and revocations with a `NOTIFY`
/// wakeup; roles serving ingress track a monotonic `seq` cursor to catch up
/// across startup, wakeups, and reconnects without dropping events.
pub(crate) async fn run_relay(host: Arc<Host>, stop: CancellationToken) {
    if !matches!(crate::plan::host_database_configured(), Ok(true)) {
        return;
    }
    host.live_hub.inner.relay_active.store(true, Ordering::Release);
    let publish_fut = run_relay_publisher(host.clone(), stop.clone());
    let listen_fut = async {
        if host.role.serves_ingress() {
            run_relay_listener(host.clone(), stop.clone()).await;
        }
    };
    let prune_fut = run_relay_pruner(host.clone(), stop.clone());
    tokio::join!(publish_fut, listen_fut, prune_fut);
    host.live_hub
        .inner
        .relay_active
        .store(false, Ordering::Release);
}

async fn run_relay_publisher(host: Arc<Host>, stop: CancellationToken) {
    const INITIAL_BACKOFF: Duration = Duration::from_millis(250);
    const MAX_BACKOFF: Duration = Duration::from_secs(5);
    let mut backoff = INITIAL_BACKOFF;
    loop {
        let next = host
            .live_hub
            .inner
            .relay_queue
            .lock()
            .expect("live hub relay lock")
            .pop_front();
        let Some(payload) = next else {
            tokio::select! {
                biased;
                () = host.live_hub.inner.relay_wake.notified() => continue,
                () = stop.cancelled() => {
                    // Flush any queued messages published right before shutdown
                    // (for example, terminal job states during drain).
                    let flush_deadline = tokio::time::Instant::now() + Duration::from_secs(2);
                    while tokio::time::Instant::now() < flush_deadline {
                        let item = host
                            .live_hub
                            .inner
                            .relay_queue
                            .lock()
                            .expect("live hub relay lock")
                            .pop_front();
                        let Some(payload) = item else {
                            break;
                        };
                        if !persist_and_notify(&host, &payload).await {
                            break;
                        }
                    }
                    break;
                }
            }
        };
        if persist_and_notify(&host, &payload).await {
            backoff = INITIAL_BACKOFF;
        } else {
            // Re-queue at the front so transient DB errors do not drop events.
            host.live_hub
                .inner
                .relay_queue
                .lock()
                .expect("live hub relay lock")
                .push_front(payload);
            tokio::select! {
                () = stop.cancelled() => break,
                () = sleep(backoff) => {}
            }
            backoff = (backoff * 2).min(MAX_BACKOFF);
        }
    }
}

async fn persist_and_notify(host: &Host, payload: &RelayPayload) -> bool {
    const PUBLISH_TIMEOUT: Duration = Duration::from_secs(3);
    let Some(json_payload) = payload.clone().into_db_json() else {
        return true;
    };
    match timeout(PUBLISH_TIMEOUT, host.engine.ensure_schema()).await {
        Ok(Ok(())) => {}
        Ok(Err(error)) => {
            eprintln!("live hub schema ensure failed: {error:#}");
            return false;
        }
        Err(_) => {
            eprintln!("live hub schema ensure timed out");
            return false;
        }
    }
    let client = match timeout(PUBLISH_TIMEOUT, host.engine.connection()).await {
        Ok(Ok(client)) => client,
        Ok(Err(error)) => {
            eprintln!("live hub publish connect failed: {error:#}");
            return false;
        }
        Err(_) => {
            eprintln!("live hub publish connect timed out");
            return false;
        }
    };
    let origin = host.live_hub.inner.instance_id.as_str();
    match timeout(
        PUBLISH_TIMEOUT,
        client.query_one(
            "WITH inserted AS (
                INSERT INTO scenery.live_events (origin, payload)
                VALUES ($1, $2)
                RETURNING seq
             )
             SELECT seq, pg_notify($3, seq::text) FROM inserted",
            &[&origin, &json_payload, &RELAY_CHANNEL],
        ),
    )
    .await
    {
        Ok(Ok(_)) => true,
        Ok(Err(error)) => {
            eprintln!("live hub publish failed: {error}");
            host.engine.reset_connection(&client);
            false
        }
        Err(_) => {
            eprintln!("live hub publish timed out");
            host.engine.reset_connection(&client);
            false
        }
    }
}

async fn run_relay_listener(host: Arc<Host>, stop: CancellationToken) {
    const INITIAL_BACKOFF: Duration = Duration::from_millis(250);
    const MAX_BACKOFF: Duration = Duration::from_secs(5);
    let mut backoff = INITIAL_BACKOFF;
    let mut cursor = LiveCursor::default();
    loop {
        if stop.is_cancelled() {
            break;
        }
        let schema_ready = tokio::select! {
            () = stop.cancelled() => break,
            result = host.engine.ensure_schema() => result,
        };
        if let Err(error) = schema_ready {
            eprintln!("live hub listener schema ensure failed: {error:#}");
            tokio::select! {
                () = stop.cancelled() => break,
                () = sleep(backoff) => {}
            }
            backoff = (backoff * 2).min(MAX_BACKOFF);
            continue;
        }
        let connected = tokio::select! {
            () = stop.cancelled() => break,
            result = crate::durable::connect_with_notifications() => result,
        };
        let (client, wakeup, driver) = match connected {
            Ok(parts) => parts,
            Err(error) => {
                eprintln!("live hub listener connect failed: {error:#}");
                tokio::select! {
                    () = stop.cancelled() => break,
                    () = sleep(backoff) => {}
                }
                backoff = (backoff * 2).min(MAX_BACKOFF);
                continue;
            }
        };
        // Establish initial (clock_timestamp(), MAX(seq), visible lookback seqs)
        // snapshot BEFORE LISTEN so pre-startup visible rows are deduplicated
        // while earlier uncommitted transactions and events committed between
        // startup and LISTEN completion are caught up rather than dropped.
        if !cursor.is_initialized() {
            let max_seen = LIVE_CURSOR_MAX_SEEN as i64;
            let init_params: [&(dyn tokio_postgres::types::ToSql + Sync); 1] = [&max_seen];
            let init_row = tokio::select! {
                () = stop.cancelled() => {
                    driver.abort();
                    break;
                }
                result = timeout(Duration::from_secs(5), client.query_one(LIVE_EVENTS_INIT_SQL, &init_params)) => result,
            };
            match init_row {
                Ok(Ok(row)) => {
                    let startup_ts: SystemTime = row.get(0);
                    let max_seq: i64 = row.get(1);
                    let mut initial_seen: Vec<i64> = row.get(2);
                    initial_seen.reverse();
                    cursor.initialize_if_needed(startup_ts, max_seq, &initial_seen);
                }
                Ok(Err(error)) => {
                    eprintln!("live hub cursor init failed: {error}");
                    driver.abort();
                    tokio::select! {
                        () = stop.cancelled() => break,
                        () = sleep(backoff) => {}
                    }
                    backoff = (backoff * 2).min(MAX_BACKOFF);
                    continue;
                }
                Err(_) => {
                    eprintln!("live hub cursor init timed out");
                    driver.abort();
                    tokio::select! {
                        () = stop.cancelled() => break,
                        () = sleep(backoff) => {}
                    }
                    backoff = (backoff * 2).min(MAX_BACKOFF);
                    continue;
                }
            }
        }
        let listen_sql = format!("LISTEN {RELAY_CHANNEL}");
        let listen_result = tokio::select! {
            () = stop.cancelled() => {
                driver.abort();
                break;
            }
            result = timeout(Duration::from_secs(5), client.batch_execute(&listen_sql)) => result,
        };
        match listen_result {
            Ok(Ok(())) => {}
            Ok(Err(error)) => {
                eprintln!("live hub LISTEN failed: {error}");
                driver.abort();
                tokio::select! {
                    () = stop.cancelled() => break,
                    () = sleep(backoff) => {}
                }
                backoff = (backoff * 2).min(MAX_BACKOFF);
                continue;
            }
            Err(_) => {
                eprintln!("live hub LISTEN timed out");
                driver.abort();
                tokio::select! {
                    () = stop.cancelled() => break,
                    () = sleep(backoff) => {}
                }
                backoff = (backoff * 2).min(MAX_BACKOFF);
                continue;
            }
        }
        // Catch up any events persisted while disconnected or between watermark init and LISTEN.
        if let Err(error) = catch_up_live_events(&host, &client, &mut cursor).await {
            eprintln!("live hub initial catch-up failed: {error:#}");
            driver.abort();
            tokio::select! {
                () = stop.cancelled() => break,
                () = sleep(backoff) => {}
            }
            backoff = (backoff * 2).min(MAX_BACKOFF);
            continue;
        }
        backoff = INITIAL_BACKOFF;
        let mut safety_poll = interval(LIVE_EVENTS_SAFETY_POLL);
        safety_poll.set_missed_tick_behavior(MissedTickBehavior::Skip);
        safety_poll.tick().await;
        loop {
            tokio::select! {
                biased;
                () = stop.cancelled() => {
                    driver.abort();
                    return;
                }
                active = wakeup.notified() => {
                    if !active {
                        break;
                    }
                    if let Err(error) = catch_up_live_events(&host, &client, &mut cursor).await {
                        eprintln!("live hub catch-up failed: {error:#}");
                        break;
                    }
                }
                _ = safety_poll.tick() => {
                    if let Err(error) = catch_up_live_events(&host, &client, &mut cursor).await {
                        eprintln!("live hub safety catch-up failed: {error:#}");
                        break;
                    }
                }
            }
        }
        driver.abort();
        tokio::select! {
            () = stop.cancelled() => break,
            () = sleep(backoff) => {}
        }
        backoff = (backoff * 2).min(MAX_BACKOFF);
    }
}

async fn catch_up_live_events(
    host: &Host,
    client: &tokio_postgres::Client,
    cursor: &mut LiveCursor,
) -> anyhow::Result<()> {
    const CATCHUP_TIMEOUT: Duration = Duration::from_secs(5);
    let sweep_watermark = cursor.watermark();
    let sweep_last_seq = cursor.last_seq();
    let mut page_after: Option<(SystemTime, i64)> = None;
    loop {
        let rows = match page_after {
            None => timeout(
                CATCHUP_TIMEOUT,
                client.query(
                    LIVE_EVENTS_CATCHUP_SQL,
                    &[&sweep_watermark, &sweep_last_seq, &LIVE_EVENTS_CATCHUP_BATCH],
                ),
            )
            .await
            .map_err(|_| anyhow::anyhow!("live events catch-up timed out"))??,
            Some((page_ts, page_seq)) => timeout(
                CATCHUP_TIMEOUT,
                client.query(
                    LIVE_EVENTS_CATCHUP_PAGE_SQL,
                    &[
                        &sweep_watermark,
                        &sweep_last_seq,
                        &page_ts,
                        &page_seq,
                        &LIVE_EVENTS_CATCHUP_BATCH,
                    ],
                ),
            )
            .await
            .map_err(|_| anyhow::anyhow!("live events catch-up timed out"))??,
        };
        let count = rows.len() as i64;
        for row in rows {
            let seq: i64 = row.get(0);
            let origin: String = row.get(1);
            let payload: Value = row.get(2);
            let created_at: SystemTime = row.get(3);
            page_after = Some((created_at, seq));
            if !cursor.accept(seq, created_at) {
                continue;
            }
            host.live_hub.apply_remote_payload(&origin, payload);
        }
        if count < LIVE_EVENTS_CATCHUP_BATCH {
            break;
        }
    }
    Ok(())
}

async fn run_relay_pruner(host: Arc<Host>, stop: CancellationToken) {
    let mut tick = interval(LIVE_EVENTS_PRUNE_INTERVAL);
    tick.set_missed_tick_behavior(MissedTickBehavior::Skip);
    tick.tick().await;
    loop {
        tokio::select! {
            biased;
            () = stop.cancelled() => break,
            _ = tick.tick() => {
                if let Ok(mut session) = host.sessions.acquire().await {
                    session.discard();
                    if matches!(
                        timeout(
                            Duration::from_secs(5),
                            session.execute(
                                "DELETE FROM scenery.live_events
                                 WHERE seq IN (
                                     SELECT seq FROM scenery.live_events
                                     WHERE created_at <= now() - interval '5 minutes'
                                     LIMIT $1
                                 )",
                                &[&LIVE_EVENTS_PRUNE_BATCH],
                            ),
                        )
                        .await,
                        Ok(Ok(_))
                    ) {
                        session.mark_reusable();
                    }
                }
            }
        }
    }
}

fn format_sse_frame(event_name: &str, data: &Value) -> Bytes {
    let payload = serde_json::to_string(data).unwrap_or_else(|_| "{}".into());
    Bytes::from(format!("event: {event_name}\ndata: {payload}\n\n"))
}

async fn verify_live_principal(host: Option<&Arc<Host>>, principal: &Claims) -> bool {
    let Some(host) = host else {
        return true;
    };
    if !principal.session.is_empty() {
        let Ok(conn) = host.engine.connection().await else {
            return false;
        };
        return matches!(principal.check_session(&conn).await, Ok(Some(_)));
    }
    if !principal.api_key_id.is_empty() {
        let Ok(conn) = host.engine.connection().await else {
            return false;
        };
        let row = conn
            .query_opt(
                "SELECT 1
                 FROM scenery.scenery_auth_api_keys k
                 JOIN scenery.scenery_auth_users u ON u.id = k.created_by_user_id
                 JOIN scenery.scenery_auth_organization_memberships m
                   ON m.user_id = k.created_by_user_id AND m.tenant_id = k.tenant_id
                 JOIN scenery.scenery_auth_tenants t ON t.id = k.tenant_id
                 WHERE k.id = $1::text::uuid
                   AND k.tenant_id = $2::text::uuid
                   AND k.revoked_at IS NULL
                   AND (k.expires_at IS NULL OR k.expires_at > now())
                   AND u.disabled_at IS NULL
                   AND m.disabled_at IS NULL
                   AND t.deleted_at IS NULL",
                &[&principal.api_key_id, &principal.tenant],
            )
            .await;
        return matches!(row, Ok(Some(_)));
    }
    true
}

/// Serves `GET /_live/jobs/{execution_id}` as an authenticated, tenant-scoped
/// Server-Sent Events stream reporting durable job progress and terminal state.
pub(crate) async fn serve_job_sse(
    host: &Arc<Host>,
    call: &Call,
    execution_id: &str,
) -> Result<Reply, Fault> {
    let principal = call
        .principal
        .as_ref()
        .ok_or_else(|| Fault::new(401, "unauthenticated", "authentication is required"))?;
    if principal.tenant.is_empty() {
        return Err(Fault::new(403, "forbidden", "tenant context is required"));
    }
    let execution_id = execution_id.trim();
    if execution_id.is_empty() || execution_id.len() > 128 {
        return Err(Fault::invalid());
    }

    let rx = host.live_hub.subscribe_jobs();
    let revocations = host.live_hub.subscribe_revocations();
    let mut initial = host.live_hub.latest_job(execution_id);

    // Authoritative ownership check: require a non-empty tenant matching the
    // authenticated principal across DB, snapshot, and live updates.
    let client = host
        .engine
        .connection()
        .await
        .map_err(|_| Fault::new(503, "unavailable", "service is unavailable"))?;
    let row = client
        .query_opt(
            "SELECT service, state, memo_json FROM scenery.durable_jobs WHERE id = $1 LIMIT 1",
            &[&execution_id],
        )
        .await
        .map_err(|_| Fault::new(503, "unavailable", "service is unavailable"))?;
    if let Some(row) = row {
        let service: String = row.get(0);
        let state: String = row.get(1);
        let memo: Value = row.get(2);
        let owner_tenant = memo["tenant_id"].as_str().unwrap_or_default();
        if owner_tenant.is_empty() || owner_tenant != principal.tenant {
            return Err(Fault::new(404, "not_found", "execution not found"));
        }
        if initial.as_ref().is_some_and(|snap| snap.tenant_id != owner_tenant) {
            initial = None;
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
    } else if let Some(ref snap) = initial {
        if snap.tenant_id.is_empty() || snap.tenant_id != principal.tenant {
            return Err(Fault::new(404, "not_found", "execution not found"));
        }
    } else {
        return Err(Fault::new(404, "not_found", "execution not found"));
    }

    let mut reply = empty(StatusCode::OK);
    header(reply.headers_mut(), "content-type", "text/event-stream; charset=utf-8");
    header(reply.headers_mut(), "cache-control", "no-store");
    header(reply.headers_mut(), "x-accel-buffering", "no");

    let stream = job_sse_stream(
        execution_id.to_owned(),
        principal.clone(),
        Some(Arc::clone(host)),
        initial,
        rx,
        revocations,
        host.stop.clone(),
    );
    *reply.body_mut() = StreamBody::new(stream).boxed_unsync();
    Ok(reply)
}

/// Serves `GET /_live/events[?events=a,b]` as an authenticated, tenant-scoped
/// SSE stream of domain events for reactive client invalidations.
pub(crate) fn serve_events_sse(
    host: &Arc<Host>,
    call: &Call,
    raw_query: Option<&str>,
) -> Result<Reply, Fault> {
    let principal = call
        .principal
        .as_ref()
        .ok_or_else(|| Fault::new(401, "unauthenticated", "authentication is required"))?;
    if principal.tenant.is_empty() {
        return Err(Fault::new(403, "forbidden", "tenant context is required"));
    }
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
    let revocations = host.live_hub.subscribe_revocations();
    let mut reply = empty(StatusCode::OK);
    header(reply.headers_mut(), "content-type", "text/event-stream; charset=utf-8");
    header(reply.headers_mut(), "cache-control", "no-store");
    header(reply.headers_mut(), "x-accel-buffering", "no");

    let stream = event_sse_stream(
        principal.clone(),
        Some(Arc::clone(host)),
        filter,
        rx,
        revocations,
        host.stop.clone(),
    );
    *reply.body_mut() = StreamBody::new(stream).boxed_unsync();
    Ok(reply)
}

struct JobSseState {
    execution_id: String,
    principal: Claims,
    host: Option<Arc<Host>>,
    initial: Option<JobProgressEvent>,
    rx: broadcast::Receiver<JobProgressEvent>,
    revocations: broadcast::Receiver<LiveRevocation>,
    stop: CancellationToken,
    keepalive: Interval,
    done: bool,
}

fn job_sse_stream(
    execution_id: String,
    principal: Claims,
    host: Option<Arc<Host>>,
    initial: Option<JobProgressEvent>,
    rx: broadcast::Receiver<JobProgressEvent>,
    revocations: broadcast::Receiver<LiveRevocation>,
    stop: CancellationToken,
) -> impl futures_util::Stream<Item = Result<Frame<Bytes>, std::io::Error>> {
    let mut keepalive = interval(KEEPALIVE_INTERVAL);
    keepalive.set_missed_tick_behavior(MissedTickBehavior::Skip);
    let state = JobSseState {
        execution_id,
        principal,
        host,
        initial,
        rx,
        revocations,
        stop,
        keepalive,
        done: false,
    };
    stream::unfold(state, |mut st| async move {
        if st.done || st.stop.is_cancelled() || st.principal.tenant.is_empty() {
            return None;
        }
        if let Some(event) = st.initial.take() {
            if event.tenant_id.is_empty() || event.tenant_id != st.principal.tenant {
                return None;
            }
            if !verify_live_principal(st.host.as_ref(), &st.principal).await {
                return None;
            }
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
                rev = st.revocations.recv() => match rev {
                    Ok(revocation) if revocation.matches(&st.principal) => return None,
                    Ok(_) => continue,
                    Err(broadcast::error::RecvError::Lagged(_)) => {
                        if !verify_live_principal(st.host.as_ref(), &st.principal).await {
                            return None;
                        }
                    }
                    Err(broadcast::error::RecvError::Closed) => return None,
                },
                msg = st.rx.recv() => match msg {
                    Ok(event) => {
                        if event.execution_id != st.execution_id {
                            continue;
                        }
                        if event.tenant_id.is_empty() || event.tenant_id != st.principal.tenant {
                            continue;
                        }
                        if !verify_live_principal(st.host.as_ref(), &st.principal).await {
                            return None;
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
                    if !verify_live_principal(st.host.as_ref(), &st.principal).await {
                        return None;
                    }
                    // Poll authoritative DB state so external cancellations
                    // (e.g., via CLI or another Host instance) emit a terminal
                    // SSE event and close the stream promptly.
                    if let Some(ref host) = st.host
                        && let Ok(client) = host.engine.connection().await
                        && let Ok(Some(row)) = client
                            .query_opt(
                                "SELECT service, state, memo_json FROM scenery.durable_jobs WHERE id = $1 LIMIT 1",
                                &[&st.execution_id],
                            )
                            .await
                    {
                        let service: String = row.get(0);
                        let state: String = row.get(1);
                        let memo: Value = row.get(2);
                        let owner_tenant = memo["tenant_id"].as_str().unwrap_or_default();
                        if owner_tenant.is_empty() || owner_tenant != st.principal.tenant {
                            return None;
                        }
                        if matches!(state.as_str(), "succeeded" | "failed" | "canceled") {
                            st.done = true;
                            let terminal = JobProgressEvent {
                                execution_id: st.execution_id.clone(),
                                service,
                                tenant_id: owner_tenant.to_owned(),
                                state,
                                stage: String::new(),
                                progress: 0.0,
                                meta: None,
                            };
                            let frame = format_sse_frame("progress", &json!(terminal));
                            return Some((Ok(Frame::data(frame)), st));
                        }
                    }
                    return Some((Ok(Frame::data(Bytes::from_static(b": keepalive\n\n"))), st));
                }
            }
        }
    })
}

struct EventSseState {
    principal: Claims,
    host: Option<Arc<Host>>,
    filter: BTreeSet<String>,
    rx: broadcast::Receiver<TenantEvent>,
    revocations: broadcast::Receiver<LiveRevocation>,
    stop: CancellationToken,
    keepalive: Interval,
    sent_ready: bool,
}

fn event_sse_stream(
    principal: Claims,
    host: Option<Arc<Host>>,
    filter: BTreeSet<String>,
    rx: broadcast::Receiver<TenantEvent>,
    revocations: broadcast::Receiver<LiveRevocation>,
    stop: CancellationToken,
) -> impl futures_util::Stream<Item = Result<Frame<Bytes>, std::io::Error>> {
    let mut keepalive = interval(KEEPALIVE_INTERVAL);
    keepalive.set_missed_tick_behavior(MissedTickBehavior::Skip);
    let state = EventSseState {
        principal,
        host,
        filter,
        rx,
        revocations,
        stop,
        keepalive,
        sent_ready: false,
    };
    stream::unfold(state, |mut st| async move {
        if st.stop.is_cancelled() || st.principal.tenant.is_empty() {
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
                rev = st.revocations.recv() => match rev {
                    Ok(revocation) if revocation.matches(&st.principal) => return None,
                    Ok(_) => continue,
                    Err(broadcast::error::RecvError::Lagged(_)) => {
                        if !verify_live_principal(st.host.as_ref(), &st.principal).await {
                            return None;
                        }
                    }
                    Err(broadcast::error::RecvError::Closed) => return None,
                },
                msg = st.rx.recv() => match msg {
                    Ok(event) => {
                        if event.tenant_id.is_empty() || event.tenant_id != st.principal.tenant {
                            continue;
                        }
                        if !st.filter.is_empty() && !st.filter.contains(&event.event) {
                            continue;
                        }
                        if !verify_live_principal(st.host.as_ref(), &st.principal).await {
                            return None;
                        }
                        let mut data = json!({
                            "event_id": event.event_id,
                            "event": event.event,
                        });
                        if let Some(payload) = event.payload {
                            data["payload"] = Value::Object(payload);
                        }
                        let frame = format_sse_frame(&event.event, &data);
                        return Some((Ok(Frame::data(frame)), st));
                    }
                    Err(broadcast::error::RecvError::Lagged(_)) => continue,
                    Err(broadcast::error::RecvError::Closed) => return None,
                },
                _ = st.keepalive.tick() => {
                    if !verify_live_principal(st.host.as_ref(), &st.principal).await {
                        return None;
                    }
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

    fn test_principal(user: &str, tenant: &str, session: &str) -> Claims {
        Claims {
            user: user.into(),
            tenant: tenant.into(),
            session: session.into(),
            ..Claims::default()
        }
    }

    #[tokio::test]
    async fn job_sse_replays_snapshot_and_completes_on_terminal_event() {
        let hub = LiveHub::new();
        let rx = hub.subscribe_jobs();
        let rev = hub.subscribe_revocations();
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
            test_principal("u1", "tenant-a", "s1"),
            None,
            hub.latest_job("job-1"),
            rx,
            rev,
            stop.clone(),
        );
        tokio::pin!(stream);
        let first = stream.next().await.unwrap().unwrap().into_data().unwrap();
        let first_text = std::str::from_utf8(&first).unwrap();
        assert!(first_text.contains("event: progress"));
        assert!(first_text.contains("\"stage\":\"optical\""));

        // Tenantless and cross-tenant updates must both be filtered out.
        hub.publish_job(JobProgressEvent {
            execution_id: "job-1".into(),
            service: "designs".into(),
            tenant_id: String::new(),
            state: "running".into(),
            stage: "tenantless-leak".into(),
            progress: 0.5,
            meta: None,
        });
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
            assert!(!text.contains("tenantless-leak"));
            if text.contains("\"state\":\"succeeded\"") {
                saw_succeeded = true;
            }
        }
        assert!(saw_succeeded);
    }

    #[tokio::test]
    async fn event_sse_filters_by_tenant_and_terminates_on_member_revocation() {
        let hub = LiveHub::new();
        let rx = hub.subscribe_events();
        let rev = hub.subscribe_revocations();
        let stop = CancellationToken::new();
        let filter = BTreeSet::from(["project.updated".to_owned()]);
        let stream = event_sse_stream(
            test_principal("u1", "tenant-a", "s1"),
            None,
            filter,
            rx,
            rev,
            stop.clone(),
        );
        tokio::pin!(stream);

        let conn = stream.next().await.unwrap().unwrap().into_data().unwrap();
        assert_eq!(conn, Bytes::from_static(b": connected\n\n"));

        hub.publish_tenant_event(TenantEvent {
            event_id: "e1".into(),
            event: "project.updated".into(),
            tenant_id: "tenant-b".into(),
            payload: None,
        });
        hub.publish_tenant_event(TenantEvent {
            event_id: "e2".into(),
            event: "design.deleted".into(),
            tenant_id: "tenant-a".into(),
            payload: None,
        });
        hub.publish_tenant_event(TenantEvent {
            event_id: "e3".into(),
            event: "project.updated".into(),
            tenant_id: "tenant-a".into(),
            payload: None,
        });

        let frame = stream.next().await.unwrap().unwrap().into_data().unwrap();
        let text = std::str::from_utf8(&frame).unwrap();
        assert!(text.contains("event: project.updated"));
        assert!(text.contains("\"event_id\":\"e3\""));
        assert!(!text.contains("\"payload\""));

        let mut visible_payload = serde_json::Map::new();
        visible_payload.insert("project_id".into(), json!("proj-42"));
        hub.publish_tenant_event(TenantEvent {
            event_id: "e3b".into(),
            event: "project.updated".into(),
            tenant_id: "tenant-a".into(),
            payload: Some(visible_payload),
        });
        let frame_with_payload = stream.next().await.unwrap().unwrap().into_data().unwrap();
        let text_with_payload = std::str::from_utf8(&frame_with_payload).unwrap();
        assert!(text_with_payload.contains("event: project.updated"));
        assert!(text_with_payload.contains("\"payload\":{\"project_id\":\"proj-42\"}"));

        // Disabling member terminates the open SSE stream immediately.
        hub.revoke_member("u1", "tenant-a");
        hub.publish_tenant_event(TenantEvent {
            event_id: "e4".into(),
            event: "project.updated".into(),
            tenant_id: "tenant-a".into(),
            payload: None,
        });
        assert!(stream.next().await.is_none());
    }

    #[tokio::test]
    async fn relay_cursor_catches_up_out_of_order_commits_and_deduplicates_origin() {
        let replica_a = LiveHub::new();
        let replica_b = LiveHub::new();
        let mut b_jobs = replica_b.subscribe_jobs();
        let mut b_events = replica_b.subscribe_events();
        let mut b_rev = replica_b.subscribe_revocations();

        let job = JobProgressEvent {
            execution_id: "job-remote-1".into(),
            service: "billing".into(),
            tenant_id: "tenant-1".into(),
            state: "running".into(),
            stage: String::new(),
            progress: 0.5,
            meta: Some(json!({"step": 2})),
        };
        let encoded_job = RelayPayload::Job(job.clone()).into_db_json().unwrap();
        let origin_a = replica_a.inner.instance_id.as_str();

        // Self-echo on replica A is ignored so local subscribers are never duplicated.
        assert!(!replica_a.apply_remote_payload(origin_a, encoded_job.clone()));
        assert!(replica_a.latest_job("job-remote-1").is_none());

        // Remote replica B updates its snapshot and broadcasts to local subscribers.
        assert!(replica_b.apply_remote_payload(origin_a, encoded_job));
        assert_eq!(replica_b.latest_job("job-remote-1"), Some(job.clone()));
        assert_eq!(b_jobs.recv().await.unwrap(), job);

        // Tenant events and revocations relay cleanly across replicas.
        let mut evt_payload = serde_json::Map::new();
        evt_payload.insert("invoice_id".into(), json!("inv-9"));
        let tenant_event = TenantEvent {
            event_id: "evt-9".into(),
            event: "invoice.paid".into(),
            tenant_id: "tenant-1".into(),
            payload: Some(evt_payload),
        };
        let encoded_event = RelayPayload::TenantEvent(tenant_event.clone())
            .into_db_json()
            .unwrap();
        assert!(replica_b.apply_remote_payload(origin_a, encoded_event));
        assert_eq!(b_events.recv().await.unwrap(), tenant_event);

        for rev in [
            LiveRevocation::ApiKey("key-42".into()),
            LiveRevocation::Session("sess-7".into()),
            LiveRevocation::Member {
                user_id: "user-1".into(),
                tenant_id: "tenant-1".into(),
            },
        ] {
            let encoded_rev = RelayPayload::Revocation(rev.clone()).into_db_json().unwrap();
            assert!(replica_b.apply_remote_payload(origin_a, encoded_rev));
            assert_eq!(b_rev.recv().await.unwrap(), rev);
        }

        // Oversized job meta (> 64 KiB) is stripped while preserving terminal state.
        let huge_job = JobProgressEvent {
            execution_id: "job-huge".into(),
            service: "ml".into(),
            tenant_id: "tenant-1".into(),
            state: "succeeded".into(),
            stage: "done".into(),
            progress: 1.0,
            meta: Some(json!({"blob": "x".repeat(80_000)})),
        };
        let encoded_huge = RelayPayload::Job(huge_job).into_db_json().unwrap();
        assert!(replica_b.apply_remote_payload(origin_a, encoded_huge));
        let received = b_jobs.recv().await.unwrap();
        assert_eq!(received.execution_id, "job-huge");
        assert_eq!(received.state, "succeeded");
        assert!(received.meta.is_none());

        // LiveCursor skips pre-startup visible rows, catches out-of-order MVCC commits
        // even >64 BIGSERIAL positions behind last_seq via the 10s time lookback,
        // deduplicates re-scanned rows, and preserves progress across reconnects.
        let t0 = SystemTime::UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let mut cursor = LiveCursor::default();
        cursor.initialize_if_needed(t0, 100, &[99, 100]);
        assert!(!cursor.accept(99, t0));
        assert!(!cursor.accept(100, t0));
        assert!(!cursor.accept(50, t0 - Duration::from_secs(30)));

        // 200 faster transactions (seq 102..=301) commit before slow seq 101.
        for offset in 0..200_i64 {
            let ts = t0 + Duration::from_millis((offset as u64 + 1) * 10);
            assert!(cursor.accept(102 + offset, ts));
        }
        assert_eq!(cursor.last_seq(), 301);
        let late_commit_ts = t0 + Duration::from_millis(200);
        assert!(
            late_commit_ts >= cursor.lookback_floor(),
            "10s lookback window must still cover late-committing transaction"
        );
        assert!(
            cursor.accept(101, late_commit_ts),
            "out-of-order BIGSERIAL commit >64 positions behind must be delivered"
        );
        // Re-scanning already-dispatched rows in the 10s window deduplicates cleanly.
        assert!(!cursor.accept(101, late_commit_ts));
        assert!(!cursor.accept(102, t0 + Duration::from_millis(10)));
        assert!(!cursor.accept(301, t0 + Duration::from_secs(2)));
        // Reconnect must NOT re-initialize or reset watermark/last_seq.
        cursor.initialize_if_needed(t0 + Duration::from_secs(60), 999, &[999]);
        assert_eq!(cursor.last_seq(), 301);
        assert!(cursor.accept(302, t0 + Duration::from_secs(3)));

        // Verify startup init + commit-safe catch-up SQL clauses with explicit timestamptz casts.
        assert!(LIVE_EVENTS_INIT_SQL.contains("clock_timestamp()"));
        assert!(LIVE_EVENTS_INIT_SQL.contains("COALESCE(MAX(seq), 0)"));
        assert!(
            LIVE_EVENTS_INIT_SQL.contains("WHERE created_at >= snap.startup_ts - interval '10 seconds'")
        );
        assert!(
            LIVE_EVENTS_CATCHUP_SQL
                .contains("WHERE created_at >= $1::timestamptz - interval '10 seconds' OR seq > $2")
        );
        assert!(LIVE_EVENTS_CATCHUP_SQL.contains("ORDER BY created_at ASC, seq ASC"));
        assert!(
            LIVE_EVENTS_CATCHUP_PAGE_SQL
                .contains("WHERE (created_at >= $1::timestamptz - interval '10 seconds' OR seq > $2)")
        );
        assert!(
            LIVE_EVENTS_CATCHUP_PAGE_SQL
                .contains("AND (created_at, seq) > ($3::timestamptz, $4)")
        );
    }

    #[test]
    fn startup_cursor_accepts_earlier_seq_committing_after_startup_while_skipping_visible_seq() {
        let t0 = SystemTime::UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let mut cursor = LiveCursor::default();
        // At startup, seq = 102 is already committed and visible in the 10s lookback
        // window, while seq = 101 began slightly earlier and is still uncommitted.
        cursor.initialize_if_needed(t0, 102, &[100, 102]);

        // Pre-startup visible rows (including seq = 102) are skipped.
        assert!(!cursor.accept(100, t0 - Duration::from_secs(2)));
        assert!(!cursor.accept(102, t0 - Duration::from_millis(500)));
        // Historical rows older than the startup lookback window are also skipped.
        assert!(!cursor.accept(80, t0 - Duration::from_secs(30)));

        // Once seq = 101 commits after startup within the lookback window, it MUST be delivered.
        let seq_101_ts = t0 - Duration::from_secs(1);
        assert!(
            cursor.accept(101, seq_101_ts),
            "uncommitted seq = 101 committing after startup must be delivered"
        );
        // Subsequent lookback scans deduplicate seq = 101 cleanly.
        assert!(!cursor.accept(101, seq_101_ts));
        assert_eq!(cursor.last_seq(), 102);
    }

    #[test]
    fn catchup_sql_explicitly_casts_timestamptz_parameters() {
        assert!(LIVE_EVENTS_CATCHUP_SQL.contains("$1::timestamptz - interval '10 seconds'"));
        assert!(LIVE_EVENTS_CATCHUP_PAGE_SQL.contains("$1::timestamptz - interval '10 seconds'"));
        assert!(LIVE_EVENTS_CATCHUP_PAGE_SQL.contains("($3::timestamptz, $4)"));
    }

    #[test]
    fn relay_queue_coalesces_progress_and_never_drops_revocations_or_terminal_jobs() {
        let mut queue = RelayQueue::new(2);
        let mk_job = |id: &str, state: &str, progress: f64| {
            RelayPayload::Job(JobProgressEvent {
                execution_id: id.into(),
                service: "svc".into(),
                tenant_id: "t1".into(),
                state: state.into(),
                stage: String::new(),
                progress,
                meta: None,
            })
        };
        queue.push(mk_job("j1", "running", 0.2));
        queue.push(mk_job("j1", "running", 0.6)); // coalesced in place
        assert_eq!(queue.items.len(), 1);
        queue.push(mk_job("j2", "running", 0.1));
        assert_eq!(queue.items.len(), 2);
        // Pushing a revocation when full evicts a non-terminal progress event, never the revocation.
        let rev = RelayPayload::Revocation(LiveRevocation::Session("s1".into()));
        queue.push(rev.clone());
        let term = mk_job("j1", "succeeded", 1.0);
        queue.push(term.clone());
        let mut drained = Vec::new();
        while let Some(item) = queue.pop_front() {
            drained.push(item);
        }
        assert!(drained.contains(&rev));
        assert!(drained.contains(&term));
    }
}
