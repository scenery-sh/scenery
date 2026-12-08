//! Rolling-window HTTP telemetry aggregator, lightweight OS process metrics,
//! and operator telemetry summary endpoint (`GET /host/v1/telemetry/summary`).

use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::Mutex;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use hyper::StatusCode;
use serde::Serialize;
use time::OffsetDateTime;

use crate::host::{Fault, Host, Reply, Scope, header, json_reply, stamp};
use crate::values;

const BUCKET_SECONDS: u64 = 10;
const NUM_BUCKETS: usize = 360; // 60 minutes at 10-second resolution.
const MAX_SERVICES_PER_BUCKET: usize = 128;
const MAX_ACTORS_PER_BUCKET: usize = 10_000;
const MAX_TENANTS_PER_BUCKET: usize = 4_096;

const HISTOGRAM_BOUNDS_MS: [f64; 31] = [
    0.5, 1.0, 2.0, 3.0, 5.0, 7.5, 10.0, 15.0, 20.0, 30.0, 40.0, 50.0, 75.0, 100.0, 150.0, 200.0,
    300.0, 400.0, 500.0, 750.0, 1000.0, 1500.0, 2000.0, 3000.0, 5000.0, 7500.0, 10000.0, 15000.0,
    20000.0, 30000.0, 60000.0,
];
const HISTOGRAM_BINS: usize = HISTOGRAM_BOUNDS_MS.len() + 1;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Window {
    M1,
    M5,
    M15,
    M60,
}

impl Window {
    pub(crate) fn parse(raw: Option<&str>) -> Result<Self, Fault> {
        match raw.map(str::trim).filter(|v| !v.is_empty()) {
            None | Some("5m") => Ok(Self::M5),
            Some("1m") => Ok(Self::M1),
            Some("15m") => Ok(Self::M15),
            Some("60m") | Some("1h") => Ok(Self::M60),
            Some(_) => Err(Fault::new(
                400,
                "invalid_argument",
                "window must be one of 1m, 5m, 15m, 60m",
            )),
        }
    }

    pub(crate) fn as_str(self) -> &'static str {
        match self {
            Self::M1 => "1m",
            Self::M5 => "5m",
            Self::M15 => "15m",
            Self::M60 => "60m",
        }
    }

    pub(crate) fn seconds(self) -> u64 {
        match self {
            Self::M1 => 60,
            Self::M5 => 300,
            Self::M15 => 900,
            Self::M60 => 3600,
        }
    }
}

#[derive(Default, Clone)]
struct ServiceBucket {
    total_requests: u64,
    errors_4xx: u64,
    errors_5xx: u64,
    latency_sum_us: u64,
    histogram: [u32; HISTOGRAM_BINS],
}

#[derive(Default)]
struct TimeBucket {
    slot_id: u64,
    total_requests: u64,
    status_2xx: u64,
    status_3xx: u64,
    status_4xx: u64,
    status_5xx: u64,
    latency_sum_us: u64,
    histogram: [u32; HISTOGRAM_BINS],
    services: HashMap<String, ServiceBucket>,
    actors: HashSet<u64>,
    tenants: HashSet<u64>,
}

impl TimeBucket {
    fn reset(&mut self, slot_id: u64) {
        self.slot_id = slot_id;
        self.total_requests = 0;
        self.status_2xx = 0;
        self.status_3xx = 0;
        self.status_4xx = 0;
        self.status_5xx = 0;
        self.latency_sum_us = 0;
        self.histogram = [0; HISTOGRAM_BINS];
        self.services.clear();
        self.actors.clear();
        self.tenants.clear();
    }
}

/// Lock-light bounded rolling-window HTTP & activity metrics aggregator.
pub(crate) struct WindowAggregator {
    buckets: Mutex<Vec<TimeBucket>>,
}

impl WindowAggregator {
    pub(crate) fn new() -> Self {
        let mut buckets = Vec::with_capacity(NUM_BUCKETS);
        for _ in 0..NUM_BUCKETS {
            buckets.push(TimeBucket::default());
        }
        Self {
            buckets: Mutex::new(buckets),
        }
    }

    pub(crate) fn record_http(
        &self,
        service: &str,
        duration: Duration,
        status_code: u16,
        actor_id: Option<&str>,
        tenant_id: Option<&str>,
    ) {
        let now_sec = unix_now_seconds();
        self.record_http_at(now_sec, service, duration, status_code, actor_id, tenant_id);
    }

    pub(crate) fn record_http_at(
        &self,
        now_sec: u64,
        service: &str,
        duration: Duration,
        status_code: u16,
        actor_id: Option<&str>,
        tenant_id: Option<&str>,
    ) {
        let slot_id = now_sec / BUCKET_SECONDS;
        let idx = (slot_id as usize) % NUM_BUCKETS;
        let latency_us = duration.as_micros().min(u64::MAX as u128) as u64;
        let latency_ms = latency_us as f64 / 1000.0;
        let bin = histogram_bin(latency_ms);

        let mut buckets = self.buckets.lock().expect("telemetry window mutex");
        let bucket = &mut buckets[idx];
        if bucket.slot_id != slot_id {
            bucket.reset(slot_id);
        }
        bucket.total_requests = bucket.total_requests.saturating_add(1);
        match status_code {
            200..=299 => bucket.status_2xx = bucket.status_2xx.saturating_add(1),
            300..=399 => bucket.status_3xx = bucket.status_3xx.saturating_add(1),
            400..=499 => bucket.status_4xx = bucket.status_4xx.saturating_add(1),
            500..=599 => bucket.status_5xx = bucket.status_5xx.saturating_add(1),
            _ => {}
        }
        bucket.latency_sum_us = bucket.latency_sum_us.saturating_add(latency_us);
        bucket.histogram[bin] = bucket.histogram[bin].saturating_add(1);

        if !service.is_empty()
            && (bucket.services.contains_key(service)
                || bucket.services.len() < MAX_SERVICES_PER_BUCKET)
        {
            let svc = bucket.services.entry(service.to_owned()).or_default();
            svc.total_requests = svc.total_requests.saturating_add(1);
            if (400..=499).contains(&status_code) {
                svc.errors_4xx = svc.errors_4xx.saturating_add(1);
            } else if (500..=599).contains(&status_code) {
                svc.errors_5xx = svc.errors_5xx.saturating_add(1);
            }
            svc.latency_sum_us = svc.latency_sum_us.saturating_add(latency_us);
            svc.histogram[bin] = svc.histogram[bin].saturating_add(1);
        }

        if let Some(actor) = actor_id.map(str::trim).filter(|a| !a.is_empty())
            && bucket.actors.len() < MAX_ACTORS_PER_BUCKET
        {
            bucket.actors.insert(fnv1a64(actor));
        }
        if let Some(tenant) = tenant_id.map(str::trim).filter(|t| !t.is_empty())
            && bucket.tenants.len() < MAX_TENANTS_PER_BUCKET
        {
            bucket.tenants.insert(fnv1a64(tenant));
        }
    }

    pub(crate) fn summarize(&self, window: Window) -> (HttpSummary, ActivitySummary) {
        self.summarize_at(unix_now_seconds(), window)
    }

    pub(crate) fn summarize_at(
        &self,
        now_sec: u64,
        window: Window,
    ) -> (HttpSummary, ActivitySummary) {
        let current_slot = now_sec / BUCKET_SECONDS;
        let span_slots = window.seconds() / BUCKET_SECONDS;
        let min_slot = current_slot.saturating_sub(span_slots.saturating_sub(1));

        let mut total_requests = 0u64;
        let mut status_2xx = 0u64;
        let mut status_3xx = 0u64;
        let mut status_4xx = 0u64;
        let mut status_5xx = 0u64;
        let mut latency_sum_us = 0u64;
        let mut combined_hist = [0u64; HISTOGRAM_BINS];
        let mut svc_acc: BTreeMap<String, ServiceAccumulator> = BTreeMap::new();
        let mut actors = HashSet::new();
        let mut tenants = HashSet::new();

        {
            let buckets = self.buckets.lock().expect("telemetry window mutex");
            for bucket in buckets.iter() {
                if bucket.total_requests == 0
                    || bucket.slot_id < min_slot
                    || bucket.slot_id > current_slot
                {
                    continue;
                }
                total_requests = total_requests.saturating_add(bucket.total_requests);
                status_2xx = status_2xx.saturating_add(bucket.status_2xx);
                status_3xx = status_3xx.saturating_add(bucket.status_3xx);
                status_4xx = status_4xx.saturating_add(bucket.status_4xx);
                status_5xx = status_5xx.saturating_add(bucket.status_5xx);
                latency_sum_us = latency_sum_us.saturating_add(bucket.latency_sum_us);
                for (dst, &src) in combined_hist.iter_mut().zip(bucket.histogram.iter()) {
                    *dst = dst.saturating_add(u64::from(src));
                }
                for (name, svc) in &bucket.services {
                    let entry = svc_acc.entry(name.clone()).or_default();
                    entry.total_requests = entry.total_requests.saturating_add(svc.total_requests);
                    entry.errors_4xx = entry.errors_4xx.saturating_add(svc.errors_4xx);
                    entry.errors_5xx = entry.errors_5xx.saturating_add(svc.errors_5xx);
                    entry.latency_sum_us = entry.latency_sum_us.saturating_add(svc.latency_sum_us);
                    for (dst, &src) in entry.histogram.iter_mut().zip(svc.histogram.iter()) {
                        *dst = dst.saturating_add(u64::from(src));
                    }
                }
                for &actor in &bucket.actors {
                    if actors.len() < MAX_ACTORS_PER_BUCKET * 4 {
                        actors.insert(actor);
                    }
                }
                for &tenant in &bucket.tenants {
                    if tenants.len() < MAX_TENANTS_PER_BUCKET * 4 {
                        tenants.insert(tenant);
                    }
                }
            }
        }

        let window_secs_f = window.seconds() as f64;
        let services = svc_acc
            .into_iter()
            .map(|(service, acc)| ServiceHttpSummary {
                service,
                total_requests: acc.total_requests,
                requests_per_second: round2(acc.total_requests as f64 / window_secs_f),
                errors_4xx: acc.errors_4xx,
                errors_5xx: acc.errors_5xx,
                latency: compute_latency(acc.total_requests, acc.latency_sum_us, &acc.histogram),
            })
            .collect();

        let (error_rate_4xx, error_rate_5xx) = if total_requests == 0 {
            (0.0, 0.0)
        } else {
            (
                round4(status_4xx as f64 / total_requests as f64),
                round4(status_5xx as f64 / total_requests as f64),
            )
        };

        let http = HttpSummary {
            total_requests,
            requests_per_second: round2(total_requests as f64 / window_secs_f),
            status_2xx,
            status_3xx,
            status_4xx,
            status_5xx,
            error_rate_4xx,
            error_rate_5xx,
            latency: compute_latency(total_requests, latency_sum_us, &combined_hist),
            services,
        };
        let activity = ActivitySummary {
            active_actors: actors.len() as u64,
            active_tenants: tenants.len() as u64,
        };
        (http, activity)
    }
}

#[derive(Default)]
struct ServiceAccumulator {
    total_requests: u64,
    errors_4xx: u64,
    errors_5xx: u64,
    latency_sum_us: u64,
    histogram: [u64; HISTOGRAM_BINS],
}

#[derive(Clone, Debug, Serialize)]
pub(crate) struct LatencyMetrics {
    pub avg_ms: f64,
    pub p50_ms: f64,
    pub p95_ms: f64,
    pub p99_ms: f64,
}

#[derive(Clone, Debug, Serialize)]
pub(crate) struct ServiceHttpSummary {
    pub service: String,
    pub total_requests: u64,
    pub requests_per_second: f64,
    pub errors_4xx: u64,
    pub errors_5xx: u64,
    pub latency: LatencyMetrics,
}

#[derive(Clone, Debug, Serialize)]
pub(crate) struct HttpSummary {
    pub total_requests: u64,
    pub requests_per_second: f64,
    pub status_2xx: u64,
    pub status_3xx: u64,
    pub status_4xx: u64,
    pub status_5xx: u64,
    pub error_rate_4xx: f64,
    pub error_rate_5xx: f64,
    pub latency: LatencyMetrics,
    pub services: Vec<ServiceHttpSummary>,
}

#[derive(Clone, Debug, Serialize)]
pub(crate) struct ActivitySummary {
    pub active_actors: u64,
    pub active_tenants: u64,
}

#[derive(Clone, Debug, Serialize)]
pub(crate) struct ProcessMetrics {
    pub pid: u32,
    pub uptime_seconds: u64,
    pub rss_bytes: u64,
    pub cpu_time_ms: u64,
}

#[derive(Clone, Debug, Serialize)]
pub(crate) struct WorkerProcessMetrics {
    pub process: String,
    pub service: String,
    pub runtime: String,
    pub state: String,
    pub pid: u32,
    pub rss_bytes: u64,
    pub cpu_time_ms: u64,
    pub restarts: u64,
}

#[derive(Clone, Debug, Default, Serialize)]
pub(crate) struct DurableQueueSummary {
    pub available: bool,
    pub staged: u64,
    pub queued: u64,
    pub running: u64,
    pub suspended: u64,
    pub failed: u64,
    pub dead_letter: u64,
    pub canceled: u64,
}

#[derive(Clone, Debug, Serialize)]
pub(crate) struct TelemetrySummary {
    pub window: String,
    pub window_seconds: u64,
    pub generated_at: String,
    pub http: HttpSummary,
    pub activity: ActivitySummary,
    pub host: ProcessMetrics,
    pub workers: Vec<WorkerProcessMetrics>,
    pub durable: DurableQueueSummary,
}

/// Shared restart counter updated by `Supervisor` on worker faults/restarts
/// and read lock-lightly by `GET /host/v1/telemetry/summary`.
#[derive(Default)]
pub(crate) struct WorkerRestartCounters {
    by_process: Mutex<BTreeMap<String, u64>>,
}

impl WorkerRestartCounters {
    pub(crate) fn record_restart(&self, process: &str) {
        let mut counts = self.by_process.lock().expect("worker restarts mutex");
        let entry = counts.entry(process.to_owned()).or_insert(0);
        *entry = entry.saturating_add(1);
    }

    pub(crate) fn snapshot(&self) -> BTreeMap<String, u64> {
        self.by_process.lock().expect("worker restarts mutex").clone()
    }
}

/// Checks whether the active capability scope is permitted to read operator
/// telemetry. Requires either an active operator principal (`superadmin` +
/// `operator_mode`) or a trusted non-public internal service or scheduler
/// invocation without an end-user principal.
pub(crate) fn authorize_summary(scope: &Scope) -> Result<(), Fault> {
    if scope.call.principal.is_some() {
        return if crate::audit::is_operator(&scope.call) {
            Ok(())
        } else {
            Err(Fault::new(
                403,
                "permission_denied",
                "operator telemetry requires operator authorization",
            ))
        };
    }
    if !scope.call.effective_origin().is_trusted_internal() {
        return Err(Fault::new(
            403,
            "permission_denied",
            "operator telemetry is not accessible from unauthenticated public routes",
        ));
    }
    Ok(())
}

/// Handles `GET /host/v1/telemetry/summary`.
pub(crate) async fn serve_summary(
    host: &Host,
    scope: &Scope,
    raw_query: Option<&str>,
) -> Result<Reply, Fault> {
    authorize_summary(scope)?;
    let params = values::query_pairs(raw_query);
    let raw_window = params
        .get("window")
        .and_then(|vals| vals.first())
        .map(String::as_str);
    let window = Window::parse(raw_window)?;

    let (http, activity) = host.telemetry.window_summary(window);
    let host_pid = std::process::id();
    let host_sample = read_process_sample(host_pid);
    let host_metrics = ProcessMetrics {
        pid: host_pid,
        uptime_seconds: host.started_at.elapsed().as_secs(),
        rss_bytes: host_sample.rss_bytes,
        cpu_time_ms: host_sample.cpu_time_ms,
    };

    let restarts = host.worker_restarts.snapshot();
    let mut workers = Vec::new();
    if let Some(generation) = host.generation() {
        for (process, slot) in &generation.workers {
            let (state, pid) = slot.telemetry_state();
            let sample = if pid > 0 {
                read_process_sample(pid)
            } else {
                ProcessSample::default()
            };
            workers.push(WorkerProcessMetrics {
                process: process.clone(),
                service: slot.program.service.clone(),
                runtime: slot.program.runtime.clone(),
                state: state.to_owned(),
                pid,
                rss_bytes: sample.rss_bytes,
                cpu_time_ms: sample.cpu_time_ms,
                restarts: restarts.get(process).copied().unwrap_or(0),
            });
        }
    }

    let durable = host.engine.queue_depth_snapshot(&host.sessions).await;
    let summary = TelemetrySummary {
        window: window.as_str().to_owned(),
        window_seconds: window.seconds(),
        generated_at: stamp(OffsetDateTime::now_utc()),
        http,
        activity,
        host: host_metrics,
        workers,
        durable,
    };

    let payload = serde_json::to_value(&summary).map_err(Fault::internal)?;
    let mut reply = json_reply(StatusCode::OK, &payload);
    header(reply.headers_mut(), "cache-control", "no-store");
    Ok(reply)
}

#[derive(Default, Clone, Copy, Debug)]
pub(crate) struct ProcessSample {
    pub rss_bytes: u64,
    pub cpu_time_ms: u64,
}

#[cfg(target_os = "linux")]
pub(crate) fn read_process_sample(pid: u32) -> ProcessSample {
    let Ok(stat) = std::fs::read_to_string(format!("/proc/{pid}/stat")) else {
        return ProcessSample::default();
    };
    // The comm field (2) is wrapped in parentheses and may contain spaces;
    // split after the last ')' to read fields starting at state (field 3).
    let Some((_, tail)) = stat.rsplit_once(')') else {
        return ProcessSample::default();
    };
    let fields: Vec<&str> = tail.split_whitespace().collect();
    // Fields after ')': 0=state, ..., 11=utime, 12=stime, ..., 21=rss (pages).
    let utime = fields.get(11).and_then(|v| v.parse::<u64>().ok()).unwrap_or(0);
    let stime = fields.get(12).and_then(|v| v.parse::<u64>().ok()).unwrap_or(0);
    let rss_pages = fields.get(21).and_then(|v| v.parse::<u64>().ok()).unwrap_or(0);
    let ticks_per_sec = unsafe { libc::sysconf(libc::_SC_CLK_TCK) }.max(1) as u64;
    let page_size = unsafe { libc::sysconf(libc::_SC_PAGESIZE) }.max(4096) as u64;
    let cpu_time_ms = utime
        .saturating_add(stime)
        .saturating_mul(1000)
        / ticks_per_sec;
    ProcessSample {
        rss_bytes: rss_pages.saturating_mul(page_size),
        cpu_time_ms,
    }
}

#[cfg(target_os = "macos")]
pub(crate) fn read_process_sample(pid: u32) -> ProcessSample {
    #[repr(C)]
    struct MachTimebaseInfo {
        numer: u32,
        denom: u32,
    }
    unsafe extern "C" {
        fn mach_timebase_info(info: *mut MachTimebaseInfo) -> libc::c_int;
    }

    let mut info = std::mem::MaybeUninit::<libc::proc_taskinfo>::zeroed();
    let size = std::mem::size_of::<libc::proc_taskinfo>() as libc::c_int;
    let ret = unsafe {
        libc::proc_pidinfo(
            pid as libc::c_int,
            libc::PROC_PIDTASKINFO,
            0,
            info.as_mut_ptr().cast(),
            size,
        )
    };
    if ret == size {
        let info = unsafe { info.assume_init() };
        let mut tb = MachTimebaseInfo { numer: 1, denom: 1 };
        let _ = unsafe { mach_timebase_info(&mut tb) };
        let numer = u128::from(tb.numer.max(1));
        let denom = u128::from(tb.denom.max(1));
        let total_ticks = u128::from(info.pti_total_user) + u128::from(info.pti_total_system);
        let cpu_ns = (total_ticks * numer) / denom;
        return ProcessSample {
            rss_bytes: info.pti_resident_size,
            cpu_time_ms: (cpu_ns / 1_000_000) as u64,
        };
    }
    if pid == std::process::id() {
        return read_self_rusage();
    }
    ProcessSample::default()
}

#[cfg(not(any(target_os = "linux", target_os = "macos")))]
pub(crate) fn read_process_sample(pid: u32) -> ProcessSample {
    if pid == std::process::id() {
        return read_self_rusage();
    }
    ProcessSample::default()
}

#[cfg(not(target_os = "linux"))]
fn read_self_rusage() -> ProcessSample {
    let mut ru = std::mem::MaybeUninit::<libc::rusage>::zeroed();
    if unsafe { libc::getrusage(libc::RUSAGE_SELF, ru.as_mut_ptr()) } != 0 {
        return ProcessSample::default();
    }
    let ru = unsafe { ru.assume_init() };
    let user_ms = (ru.ru_utime.tv_sec as u64)
        .saturating_mul(1000)
        .saturating_add((ru.ru_utime.tv_usec as u64) / 1000);
    let sys_ms = (ru.ru_stime.tv_sec as u64)
        .saturating_mul(1000)
        .saturating_add((ru.ru_stime.tv_usec as u64) / 1000);
    #[cfg(target_os = "macos")]
    let rss_bytes = ru.ru_maxrss.max(0) as u64;
    #[cfg(not(target_os = "macos"))]
    let rss_bytes = (ru.ru_maxrss.max(0) as u64).saturating_mul(1024);
    ProcessSample {
        rss_bytes,
        cpu_time_ms: user_ms.saturating_add(sys_ms),
    }
}

fn histogram_bin(ms: f64) -> usize {
    for (idx, &bound) in HISTOGRAM_BOUNDS_MS.iter().enumerate() {
        if ms <= bound {
            return idx;
        }
    }
    HISTOGRAM_BOUNDS_MS.len()
}

fn compute_latency(total: u64, sum_us: u64, hist: &[u64; HISTOGRAM_BINS]) -> LatencyMetrics {
    if total == 0 {
        return LatencyMetrics {
            avg_ms: 0.0,
            p50_ms: 0.0,
            p95_ms: 0.0,
            p99_ms: 0.0,
        };
    }
    let avg_ms = round2((sum_us as f64 / 1000.0) / total as f64);
    LatencyMetrics {
        avg_ms,
        p50_ms: round2(percentile_ms(total, hist, 0.50)),
        p95_ms: round2(percentile_ms(total, hist, 0.95)),
        p99_ms: round2(percentile_ms(total, hist, 0.99)),
    }
}

fn percentile_ms(total: u64, hist: &[u64; HISTOGRAM_BINS], q: f64) -> f64 {
    if total == 0 {
        return 0.0;
    }
    let target = (total as f64 * q).ceil().max(1.0) as u64;
    let mut cumulative = 0u64;
    let mut lower = 0.0f64;
    for (idx, &count) in hist.iter().enumerate() {
        if count == 0 {
            if let Some(&bound) = HISTOGRAM_BOUNDS_MS.get(idx) {
                lower = bound;
            }
            continue;
        }
        let prev = cumulative;
        cumulative = cumulative.saturating_add(count);
        if cumulative >= target {
            let Some(&upper) = HISTOGRAM_BOUNDS_MS.get(idx) else {
                return *HISTOGRAM_BOUNDS_MS.last().unwrap_or(&60000.0);
            };
            let fraction = (target.saturating_sub(prev)) as f64 / count as f64;
            return lower + (upper - lower) * fraction;
        }
        if let Some(&bound) = HISTOGRAM_BOUNDS_MS.get(idx) {
            lower = bound;
        }
    }
    *HISTOGRAM_BOUNDS_MS.last().unwrap_or(&60000.0)
}

fn unix_now_seconds() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_secs())
}

fn fnv1a64(input: &str) -> u64 {
    let mut hash = 0xcbf29ce484222325u64;
    for byte in input.as_bytes() {
        hash ^= u64::from(*byte);
        hash = hash.wrapping_mul(0x100000001b3);
    }
    hash
}

fn round2(v: f64) -> f64 {
    (v * 100.0).round() / 100.0
}

fn round4(v: f64) -> f64 {
    (v * 10000.0).round() / 10000.0
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::auth::Claims;
    use crate::host::ScopeGuard;
    use serde_json::json;
    use tokio_util::sync::CancellationToken;

    #[test]
    fn rolling_window_aggregates_percentiles_errors_services_and_expiry() {
        let agg = WindowAggregator::new();
        // Old request at t = 1000 (outside 5m window when querying at t = 1500).
        agg.record_http_at(
            1000,
            "legacy",
            Duration::from_millis(500),
            500,
            Some("u-old"),
            Some("t-old"),
        );

        // Recent requests within 1m of t = 1500.
        for i in 0..80 {
            agg.record_http_at(
                1480 + (i % 20),
                "orders",
                Duration::from_millis(10),
                200,
                Some(if i % 2 == 0 { "u1" } else { "u2" }),
                Some("t1"),
            );
        }
        for _ in 0..15 {
            agg.record_http_at(
                1495,
                "orders",
                Duration::from_millis(100),
                404,
                Some("u3"),
                Some("t2"),
            );
        }
        for _ in 0..5 {
            agg.record_http_at(
                1499,
                "billing",
                Duration::from_millis(1000),
                503,
                Some("u1"),
                Some("t1"),
            );
        }

        let (http_5m, activity_5m) = agg.summarize_at(1500, Window::M5);
        assert_eq!(http_5m.total_requests, 100);
        assert_eq!(http_5m.status_2xx, 80);
        assert_eq!(http_5m.status_4xx, 15);
        assert_eq!(http_5m.status_5xx, 5);
        assert_eq!(http_5m.error_rate_4xx, 0.15);
        assert_eq!(http_5m.error_rate_5xx, 0.05);
        assert!(http_5m.latency.p50_ms <= http_5m.latency.p95_ms);
        assert!(http_5m.latency.p95_ms <= http_5m.latency.p99_ms);
        assert!(http_5m.latency.p50_ms <= 15.0);
        assert!(http_5m.latency.p99_ms >= 500.0);
        assert_eq!(http_5m.services.len(), 2);
        assert_eq!(http_5m.services[0].service, "billing");
        assert_eq!(http_5m.services[0].errors_5xx, 5);
        assert_eq!(http_5m.services[1].service, "orders");
        assert_eq!(http_5m.services[1].total_requests, 95);
        assert_eq!(activity_5m.active_actors, 3);
        assert_eq!(activity_5m.active_tenants, 2);

        // 15m window includes the t=1000 legacy request (500s ago <= 900s).
        let (http_15m, activity_15m) = agg.summarize_at(1500, Window::M15);
        assert_eq!(http_15m.total_requests, 101);
        assert_eq!(activity_15m.active_actors, 4);
        assert_eq!(activity_15m.active_tenants, 3);
    }

    #[test]
    fn authorization_gates_summary_to_operators_or_internal_services() {
        let mk_scope = |principal: Option<Claims>, exposed: bool| {
            let guard = ScopeGuard::test();
            let mut call = guard.scope.call.clone();
            call.principal = principal;
            if exposed {
                call.request = Some(std::sync::Arc::new(json!({
                    "api": {"exposed": true, "auth_required": false}
                })));
            }
            Scope {
                id: "test-scope".into(),
                call,
                service: "ops/service/ops".into(),
                operation: "ops/operation/summary".into(),
                endpoint: "ops/binding/summary".into(),
                token: "tok".into(),
                cancel: CancellationToken::new(),
            }
        };

        // Regular authenticated user denied.
        let regular = mk_scope(
            Some(Claims {
                user: "u1".into(),
                tenant: "t1".into(),
                ..Claims::default()
            }),
            true,
        );
        assert_eq!(authorize_summary(&regular).err().unwrap().status, StatusCode::FORBIDDEN);

        // Superadmin without operator_mode denied.
        let inactive_op = mk_scope(
            Some(Claims {
                user: "admin".into(),
                tenant: "t1".into(),
                superadmin: true,
                operator_mode: false,
                ..Claims::default()
            }),
            true,
        );
        assert_eq!(
            authorize_summary(&inactive_op).err().unwrap().status,
            StatusCode::FORBIDDEN
        );

        // Superadmin with operator_mode allowed.
        let active_op = mk_scope(
            Some(Claims {
                user: "admin".into(),
                tenant: "t1".into(),
                superadmin: true,
                operator_mode: true,
                ..Claims::default()
            }),
            true,
        );
        assert!(authorize_summary(&active_op).is_ok());

        // Public unauthenticated HTTP endpoint denied.
        let public_http = mk_scope(None, true);
        assert_eq!(
            authorize_summary(&public_http).err().unwrap().status,
            StatusCode::FORBIDDEN
        );

        // Durable job enqueued from an anonymous public HTTP route preserves
        // PublicHttp origin across dispatch_memo -> restore_call_from_memo and
        // stays denied.
        let mut public_call = public_http.call.clone();
        public_call.origin = crate::host::CallOrigin::PublicHttp;
        let public_memo = crate::durable::dispatch_memo(&public_call);
        let mut restored_public = ScopeGuard::test().scope.call.clone();
        crate::durable::restore_call_from_memo(&mut restored_public, &public_memo);
        let restored_public_scope = Scope {
            id: "test-scope".into(),
            call: restored_public,
            service: "ops/service/ops".into(),
            operation: "ops/operation/summary".into(),
            endpoint: "ops/binding/summary".into(),
            token: "tok".into(),
            cancel: CancellationToken::new(),
        };
        assert_eq!(
            authorize_summary(&restored_public_scope)
                .err()
                .unwrap()
                .status,
            StatusCode::FORBIDDEN
        );

        // Scheduled durable job preserves Scheduler origin without creating
        // synthetic Claims, so operator telemetry succeeds.
        let mut sched_call = ScopeGuard::test().scope.call.clone();
        sched_call.origin = crate::host::CallOrigin::Scheduler;
        sched_call.workload = Some(json!({
            "workload": "scheduler",
            "workload_identity": "std.workload_identity.scheduler"
        }));
        let sched_memo = crate::durable::dispatch_memo(&sched_call);
        let mut restored_sched = ScopeGuard::test().scope.call.clone();
        crate::durable::restore_call_from_memo(&mut restored_sched, &sched_memo);
        assert!(restored_sched.principal.is_none());
        assert!(restored_sched.workload.is_some());
        let restored_sched_scope = Scope {
            id: "test-scope".into(),
            call: restored_sched,
            service: "ops/service/ops".into(),
            operation: "ops/operation/summary".into(),
            endpoint: "ops/binding/summary".into(),
            token: "tok".into(),
            cancel: CancellationToken::new(),
        };
        assert!(authorize_summary(&restored_sched_scope).is_ok());

        // Legacy durable job memo without persisted origin fails closed.
        let mut legacy_call = ScopeGuard::test().scope.call.clone();
        crate::durable::restore_call_from_memo(&mut legacy_call, &json!({}));
        let legacy_scope = Scope {
            id: "test-scope".into(),
            call: legacy_call,
            service: "ops/service/ops".into(),
            operation: "ops/operation/summary".into(),
            endpoint: "ops/binding/summary".into(),
            token: "tok".into(),
            cancel: CancellationToken::new(),
        };
        assert_eq!(
            authorize_summary(&legacy_scope).err().unwrap().status,
            StatusCode::FORBIDDEN
        );

        // Internal/scheduled service call without exposed HTTP request allowed.
        let internal_svc = mk_scope(None, false);
        assert!(authorize_summary(&internal_svc).is_ok());
        let internal_memo = crate::durable::dispatch_memo(&internal_svc.call);
        let mut restored_internal = ScopeGuard::test().scope.call.clone();
        crate::durable::restore_call_from_memo(&mut restored_internal, &internal_memo);
        let restored_internal_scope = Scope {
            id: "test-scope".into(),
            call: restored_internal,
            service: "ops/service/ops".into(),
            operation: "ops/operation/summary".into(),
            endpoint: "ops/binding/summary".into(),
            token: "tok".into(),
            cancel: CancellationToken::new(),
        };
        assert!(authorize_summary(&restored_internal_scope).is_ok());
    }

    #[test]
    fn host_process_sample_reads_live_rss() {
        let sample = read_process_sample(std::process::id());
        assert!(sample.rss_bytes > 0, "expected positive RSS bytes for current process");
    }
}
