//! Compact the local development journal without changing worker retry policy.
//! Counts are deltas, so rotation and out-of-order reads need no deduplication.

use std::sync::Mutex;
use std::time::Duration;

use serde_json::{Value, json};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

use crate::supervisor::EventTarget;

pub(crate) struct Journal {
    target: EventTarget,
    tracker: Mutex<Tracker>,
}

impl Journal {
    pub(crate) fn new(target: EventTarget) -> Self {
        Self {
            target,
            tracker: Mutex::default(),
        }
    }

    async fn write(&self, mut events: Vec<Value>) {
        if events.is_empty() {
            return;
        }
        for event in &mut events {
            event["app"] = self.target.app.clone();
        }
        let _ = crate::dev::journal_batch(&self.target.path, &events).await;
    }

    pub(crate) async fn flush(&self, all: bool) {
        let events = self
            .tracker
            .lock()
            .expect("runtime faults")
            .flush(OffsetDateTime::now_utc(), all);
        self.write(events).await;
    }

    pub(crate) async fn run(&self, stop: &tokio_util::sync::CancellationToken) {
        loop {
            let seconds = 60 - u64::from(OffsetDateTime::now_utc().second());
            tokio::select! {
                () = stop.cancelled() => return,
                () = tokio::time::sleep(Duration::from_secs(seconds)) => self.flush(false).await,
            }
        }
    }
}

// Capture the generation when work starts. A slow poll from an old worker
// must never resolve a fault observed after a reload.
pub(crate) struct Operation<'a> {
    pub journal: Option<&'a Journal>,
    pub generation: u64,
    pub component: &'static str,
    pub target: &'a str,
}

impl Operation<'_> {
    pub(crate) async fn finish(self, error: Option<&str>) {
        let Some(journal) = self.journal else { return };
        let events = journal.tracker.lock().expect("runtime faults").observe(
            self.generation,
            self.component,
            self.target,
            error,
            OffsetDateTime::now_utc(),
        );
        journal.write(events).await;
    }
}

#[derive(Default)]
struct Tracker {
    // At most one open episode per declared target, component and error class.
    active: Vec<Episode>,
}

impl Tracker {
    fn observe(
        &mut self,
        generation: u64,
        component: &'static str,
        target: &str,
        error: Option<&str>,
        at: OffsetDateTime,
    ) -> Vec<Value> {
        let mut events = Vec::new();
        self.active.retain_mut(|episode| {
            if episode.generation < generation {
                episode.flush(&mut events);
                return false;
            }
            if error.is_none() && episode.matches(generation, component, target) {
                episode.flush(&mut events);
                events.push(episode.event("runtime_recovered", at));
                return false;
            }
            true
        });
        let Some(class) = error else { return events };
        if let Some(episode) = self
            .active
            .iter_mut()
            .find(|e| e.matches(generation, component, target) && e.class == class)
        {
            if !episode.same_minute(at) {
                episode.flush(&mut events);
            }
            episode.last = at;
            episode.pending += 1;
        } else {
            let mut episode = Episode {
                generation,
                component,
                target: target.to_owned(),
                class: class.to_owned(),
                id: crate::process::random_hex::<12>().unwrap_or_else(|_| {
                    format!("{}-{}", std::process::id(), at.unix_timestamp_nanos())
                }),
                first: at,
                last: at,
                pending: 1,
            };
            // Make the first failure visible immediately, even if the host crashes.
            episode.flush(&mut events);
            self.active.push(episode);
        }
        events
    }

    fn flush(&mut self, now: OffsetDateTime, all: bool) -> Vec<Value> {
        let mut events = Vec::new();
        for episode in &mut self.active {
            if all || !episode.same_minute(now) {
                episode.flush(&mut events);
            }
        }
        events
    }
}

struct Episode {
    generation: u64,
    component: &'static str,
    target: String,
    class: String,
    id: String,
    first: OffsetDateTime,
    last: OffsetDateTime,
    pending: u64,
}

impl Episode {
    fn matches(&self, generation: u64, component: &str, target: &str) -> bool {
        self.generation == generation && self.component == component && self.target == target
    }

    fn same_minute(&self, at: OffsetDateTime) -> bool {
        self.last.unix_timestamp().div_euclid(60) == at.unix_timestamp().div_euclid(60)
    }

    fn flush(&mut self, events: &mut Vec<Value>) {
        if self.pending > 0 {
            events.push(self.event("runtime_fault", self.last));
            self.pending = 0;
        }
    }

    fn event(&self, kind: &str, at: OffsetDateTime) -> Value {
        json!({
            "at": at.format(&Rfc3339).expect("UTC timestamp"),
            "kind": kind,
            "generation": self.generation,
            "runtime_fault": {
                "component": self.component,
                "target": self.target,
                "error_class": self.class,
                "episode_id": self.id,
                "first_at": self.first.format(&Rfc3339).expect("UTC timestamp"),
                "last_at": self.last.format(&Rfc3339).expect("UTC timestamp"),
                "count": self.pending,
            }
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use time::macros::datetime;

    #[test]
    fn first_fault_is_immediate_and_repeats_are_minute_deltas() {
        let start = datetime!(2026-01-02 12:00:00 UTC);
        let mut tracker = Tracker::default();
        let mut records = Vec::new();
        for second in 0..125 {
            let at = start + Duration::from_secs(second);
            let fresh = tracker.observe(1, "engine", "job", Some("timeout"), at);
            if second == 0 {
                assert_eq!(fresh[0]["runtime_fault"]["count"], 1);
            }
            records.extend(fresh);
            if second == 119 {
                records.extend(tracker.flush(at + Duration::from_secs(1), false));
            }
        }
        let healthy = start + Duration::from_secs(130);
        records.extend(tracker.observe(1, "engine", "job", None, healthy));
        let counts: Vec<_> = records
            .iter()
            .map(|e| e["runtime_fault"]["count"].as_u64().unwrap())
            .collect();
        assert_eq!(counts, [1, 59, 60, 5, 0]);
        assert_eq!(records[1]["at"], "2026-01-02T12:00:59Z");
        assert_eq!(records[2]["at"], "2026-01-02T12:01:59Z");
        assert_eq!(records[4]["kind"], "runtime_recovered");
        assert_eq!(records[4]["at"], "2026-01-02T12:02:10Z");
        let fault = &records[4]["runtime_fault"];
        assert_eq!(fault["first_at"], "2026-01-02T12:00:00Z");
        assert_eq!(fault["last_at"], "2026-01-02T12:02:04Z");
        assert!(
            records
                .iter()
                .all(|e| e["runtime_fault"]["episode_id"] == fault["episode_id"])
        );
        assert!(
            tracker
                .observe(1, "engine", "job", None, healthy)
                .is_empty()
        );
        assert!(tracker.flush(healthy, true).is_empty());
        assert_ne!(
            tracker.observe(1, "engine", "job", Some("timeout"), healthy)[0]["runtime_fault"]["episode_id"],
            fault["episode_id"]
        );
    }

    #[test]
    fn recovery_is_scoped_and_reloads_do_not_imply_success() {
        let now = datetime!(2026-01-02 12:00:00 UTC);
        let mut tracker = Tracker::default();
        for (component, target, class) in [
            ("engine", "a", "timeout"),
            ("engine", "a", "deadlock"),
            ("engine", "b", "timeout"),
            ("schedule", "a", "timeout"),
        ] {
            assert_eq!(
                tracker
                    .observe(1, component, target, Some(class), now)
                    .len(),
                1
            );
        }
        let closed = tracker.observe(1, "engine", "a", None, now);
        assert_eq!(closed.len(), 2);
        assert!(closed.iter().all(|e| e["kind"] == "runtime_recovered"
            && e["runtime_fault"]["target"] == "a"
            && e["runtime_fault"]["component"] == "engine"));
        assert!(
            tracker
                .observe(1, "engine", "b", Some("timeout"), now)
                .is_empty()
        );
        let reload = tracker.observe(2, "engine", "b", Some("timeout"), now);
        assert_eq!(reload.len(), 2);
        assert!(reload.iter().all(|e| e["kind"] == "runtime_fault"));
        assert_eq!(reload[0]["generation"], 1);
        assert_eq!(reload[1]["generation"], 2);
        assert!(tracker.observe(1, "engine", "b", None, now).is_empty());
        assert!(
            tracker
                .observe(2, "engine", "b", Some("timeout"), now)
                .is_empty()
        );
        let drain = tracker.flush(now, true);
        assert_eq!(drain.len(), 1);
        assert_eq!(drain[0]["generation"], 2);
        assert_eq!(drain[0]["kind"], "runtime_fault");
        assert!(tracker.flush(now, true).is_empty());
    }
}
