use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

const MAX_CACHE_ENTRIES: usize = 16_384;
const MAX_GENERATION_KEYS: usize = 16_384;
const MAX_CACHE_TTL: Duration = Duration::from_secs(300);

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub(crate) struct AuthzCacheKey {
    pub binding_address: String,
    pub operation: String,
    pub tenant_id: String,
    pub principal_id: String,
    pub session_id: String,
    pub auth_method: String,
    pub actor_uid: String,
    pub impersonation_id: String,
    pub superadmin: bool,
    pub operator_mode: bool,
    pub api_key_id: String,
    pub api_key_profile: String,
    pub scopes: Vec<String>,
    pub resource_id: String,
    pub action: String,
}

struct CacheEntry {
    seq: u64,
    allowed: bool,
    expires_at: Instant,
    events: Vec<String>,
}

struct CacheState {
    next_seq: u64,
    next_gen: u64,
    /// Fallback floor bumped only when a per-key generation map is compacted.
    epoch_gen: u64,
    entries: HashMap<AuthzCacheKey, CacheEntry>,
    /// Strictly synchronized FIFO eviction index (`by_seq.len() == entries.len()`).
    by_seq: BTreeMap<u64, AuthzCacheKey>,
    /// Index from `(tenant_id, event_name)` to cached keys for fast invalidation.
    by_event: HashMap<(String, String), HashSet<AuthzCacheKey>>,
    /// Index from `event_name` to cached keys across all tenants (for workload/scheduled events).
    by_global_event: HashMap<String, HashSet<AuthzCacheKey>>,
    /// Scoped invalidation generations so unrelated tenants/events never invalidate a check.
    event_gen: HashMap<(String, String), u64>,
    global_event_gen: HashMap<String, u64>,
    member_gen: HashMap<(String, String), u64>,
}

/// Bounded Host-side cache for declarative resource-level authorization hooks
/// (`authorization.check`). Supports TTL expiry, tenant/workload domain-event
/// invalidation, scoped generation-checked writes to prevent stale in-flight
/// restores without false invalidations from unrelated events, and immediate
/// invalidation on organization membership/role changes.
#[derive(Clone)]
pub(crate) struct AuthzCache {
    inner: Arc<Mutex<CacheState>>,
    /// Single-flight gate for throttled cross-replica DB invalidation sync:
    /// stores `(last_local_sync, last_db_clock_micros)`.
    pub(crate) sync_gate: Arc<tokio::sync::Mutex<Option<(Instant, i64)>>>,
}

impl AuthzCache {
    pub(crate) fn new() -> Self {
        Self {
            inner: Arc::new(Mutex::new(CacheState {
                next_seq: 0,
                next_gen: 0,
                epoch_gen: 0,
                entries: HashMap::new(),
                by_seq: BTreeMap::new(),
                by_event: HashMap::new(),
                by_global_event: HashMap::new(),
                event_gen: HashMap::new(),
                global_event_gen: HashMap::new(),
                member_gen: HashMap::new(),
            })),
            sync_gate: Arc::new(tokio::sync::Mutex::new(None)),
        }
    }

    pub(crate) fn is_empty(&self) -> bool {
        self.inner.lock().expect("authz cache lock").entries.is_empty()
    }

    pub(crate) fn clear(&self) {
        let mut state = self.inner.lock().expect("authz cache lock");
        let generation = Self::bump_gen(&mut state);
        state.epoch_gen = generation;
        state.entries.clear();
        state.by_seq.clear();
        state.by_event.clear();
        state.by_global_event.clear();
        state.event_gen.clear();
        state.global_event_gen.clear();
        state.member_gen.clear();
    }

    pub(crate) fn generation_for(
        &self,
        tenant_id: &str,
        principal_id: &str,
        invalidate_on: &[String],
    ) -> u64 {
        let state = self.inner.lock().expect("authz cache lock");
        Self::generation_for_locked(&state, tenant_id, principal_id, invalidate_on)
    }

    fn generation_for_locked(
        state: &CacheState,
        tenant_id: &str,
        principal_id: &str,
        invalidate_on: &[String],
    ) -> u64 {
        let mut max_gen = state.epoch_gen;
        if let Some(&g) = state
            .member_gen
            .get(&(tenant_id.to_owned(), principal_id.to_owned()))
        {
            max_gen = max_gen.max(g);
        }
        for ev in invalidate_on {
            let ev = ev.trim();
            if ev.is_empty() {
                continue;
            }
            if let Some(&g) = state.event_gen.get(&(tenant_id.to_owned(), ev.to_owned())) {
                max_gen = max_gen.max(g);
            }
            if let Some(&g) = state.global_event_gen.get(ev) {
                max_gen = max_gen.max(g);
            }
        }
        max_gen
    }

    fn bump_gen(state: &mut CacheState) -> u64 {
        state.next_gen = state.next_gen.wrapping_add(1);
        state.next_gen
    }

    pub(crate) fn get(&self, key: &AuthzCacheKey) -> Option<bool> {
        let mut state = self.inner.lock().expect("authz cache lock");
        let now = Instant::now();
        if let Some(entry) = state.entries.get(key) {
            if entry.expires_at > now {
                return Some(entry.allowed);
            }
            Self::remove_locked(&mut state, key);
        }
        None
    }

    /// Inserts a decision only if no relevant invalidation occurred since `started_gen`.
    /// Returns `true` when the cache state remained fresh, or `false` if a
    /// relevant concurrent invalidation raced with the in-flight check.
    pub(crate) fn insert_if_fresh(
        &self,
        key: AuthzCacheKey,
        allowed: bool,
        ttl: Duration,
        invalidate_on: &[String],
        started_gen: u64,
    ) -> bool {
        let mut state = self.inner.lock().expect("authz cache lock");
        if Self::generation_for_locked(&state, &key.tenant_id, &key.principal_id, invalidate_on)
            != started_gen
        {
            return false;
        }
        let ttl = ttl.min(MAX_CACHE_TTL);
        if ttl.is_zero() {
            return true;
        }
        if state.entries.contains_key(&key) {
            Self::remove_locked(&mut state, &key);
        }
        while state.entries.len() >= MAX_CACHE_ENTRIES {
            let Some((_, oldest)) = state.by_seq.pop_first() else {
                break;
            };
            Self::remove_locked(&mut state, &oldest);
        }
        let seq = state.next_seq;
        state.next_seq = state.next_seq.wrapping_add(1);
        let events: Vec<String> = invalidate_on
            .iter()
            .map(|e| e.trim().to_owned())
            .filter(|e| !e.is_empty())
            .collect();
        for ev in &events {
            state
                .by_event
                .entry((key.tenant_id.clone(), ev.clone()))
                .or_default()
                .insert(key.clone());
            state
                .by_global_event
                .entry(ev.clone())
                .or_default()
                .insert(key.clone());
        }
        state.by_seq.insert(seq, key.clone());
        state.entries.insert(
            key,
            CacheEntry {
                seq,
                allowed,
                expires_at: Instant::now() + ttl,
                events,
            },
        );
        true
    }

    pub(crate) fn invalidate_tenant_event(&self, tenant_id: &str, event_name: &str) {
        if tenant_id.is_empty() || event_name.is_empty() {
            return;
        }
        let mut state = self.inner.lock().expect("authz cache lock");
        let generation = Self::bump_gen(&mut state);
        if state.event_gen.len() >= MAX_GENERATION_KEYS {
            state.event_gen.clear();
            state.epoch_gen = generation;
        }
        state
            .event_gen
            .insert((tenant_id.to_owned(), event_name.to_owned()), generation);
        if let Some(keys) = state
            .by_event
            .remove(&(tenant_id.to_owned(), event_name.to_owned()))
        {
            for key in keys {
                Self::remove_locked(&mut state, &key);
            }
        }
    }

    pub(crate) fn invalidate_event_all_tenants(&self, event_name: &str) {
        if event_name.is_empty() {
            return;
        }
        let mut state = self.inner.lock().expect("authz cache lock");
        let generation = Self::bump_gen(&mut state);
        if state.global_event_gen.len() >= MAX_GENERATION_KEYS {
            state.global_event_gen.clear();
            state.epoch_gen = generation;
        }
        state
            .global_event_gen
            .insert(event_name.to_owned(), generation);
        if let Some(keys) = state.by_global_event.remove(event_name) {
            for key in keys {
                Self::remove_locked(&mut state, &key);
            }
        }
    }

    pub(crate) fn invalidate_member(&self, user_id: &str, tenant_id: &str) {
        if user_id.is_empty() || tenant_id.is_empty() {
            return;
        }
        let mut state = self.inner.lock().expect("authz cache lock");
        let generation = Self::bump_gen(&mut state);
        if state.member_gen.len() >= MAX_GENERATION_KEYS {
            state.member_gen.clear();
            state.epoch_gen = generation;
        }
        state
            .member_gen
            .insert((tenant_id.to_owned(), user_id.to_owned()), generation);
        let doomed: Vec<AuthzCacheKey> = state
            .entries
            .keys()
            .filter(|k| k.principal_id == user_id && k.tenant_id == tenant_id)
            .cloned()
            .collect();
        for key in doomed {
            Self::remove_locked(&mut state, &key);
        }
    }

    fn remove_locked(state: &mut CacheState, key: &AuthzCacheKey) {
        if let Some(entry) = state.entries.remove(key) {
            state.by_seq.remove(&entry.seq);
            for ev in entry.events {
                let idx_key = (key.tenant_id.clone(), ev.clone());
                if let Some(set) = state.by_event.get_mut(&idx_key) {
                    set.remove(key);
                    if set.is_empty() {
                        state.by_event.remove(&idx_key);
                    }
                }
                if let Some(set) = state.by_global_event.get_mut(&ev) {
                    set.remove(key);
                    if set.is_empty() {
                        state.by_global_event.remove(&ev);
                    }
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn key(binding: &str, tenant: &str, user: &str, res: &str, scopes: &[&str]) -> AuthzCacheKey {
        AuthzCacheKey {
            binding_address: binding.into(),
            operation: "projects/operation/check_access".into(),
            tenant_id: tenant.into(),
            principal_id: user.into(),
            session_id: "sess-1".into(),
            auth_method: "session".into(),
            actor_uid: String::new(),
            impersonation_id: String::new(),
            superadmin: false,
            operator_mode: false,
            api_key_id: String::new(),
            api_key_profile: String::new(),
            scopes: scopes.iter().map(|s| (*s).to_owned()).collect(),
            resource_id: res.into(),
            action: "read".into(),
        }
    }

    #[test]
    fn caches_decisions_separates_privileges_and_scopes_generations() {
        let cache = AuthzCache::new();
        let k1 = key("orders/binding/a", "t1", "u1", "proj-1", &["projects:read"]);
        let k1_no_scope = key("orders/binding/a", "t1", "u1", "proj-1", &[]);
        let k_other_policy = key("orders/binding/b", "t1", "u1", "proj-1", &["projects:read"]);
        let k2 = key("orders/binding/a", "t2", "u1", "proj-1", &["projects:read"]);
        let events = vec!["project.membership_changed".to_owned()];

        let g_k1 = cache.generation_for("t1", "u1", &events);
        // An unrelated event in another tenant or on another topic does NOT invalidate g_k1.
        cache.invalidate_tenant_event("t2", "project.membership_changed");
        cache.invalidate_tenant_event("t1", "billing.invoice_paid");
        assert!(cache.insert_if_fresh(k1.clone(), true, Duration::from_secs(30), &events, g_k1));
        assert_eq!(cache.get(&k1), Some(true));
        // A session with different scopes does NOT share the cached decision.
        assert_eq!(cache.get(&k1_no_scope), None);

        let g_other = cache.generation_for("t1", "u1", &[]);
        assert!(cache.insert_if_fresh(
            k_other_policy.clone(),
            true,
            Duration::from_secs(30),
            &[],
            g_other
        ));
        let g_k2 = cache.generation_for("t2", "u1", &events);
        assert!(cache.insert_if_fresh(k2.clone(), true, Duration::from_secs(30), &events, g_k2));

        // Relevant tenant event invalidates k1 and blocks stale in-flight write.
        let inflight_gen = cache.generation_for("t1", "u1", &events);
        cache.invalidate_tenant_event("t1", "project.membership_changed");
        assert_eq!(cache.get(&k1), None);
        assert_eq!(cache.get(&k_other_policy), Some(true));
        assert_eq!(cache.get(&k2), Some(true));
        assert!(!cache.insert_if_fresh(
            k1.clone(),
            true,
            Duration::from_secs(30),
            &events,
            inflight_gen
        ));

        // Workload/scheduled event invalidates across all tenants.
        cache.invalidate_event_all_tenants("project.membership_changed");
        assert_eq!(cache.get(&k2), None);

        // Member invalidation drops entries and keeps by_seq synchronized.
        cache.invalidate_member("u1", "t1");
        assert_eq!(cache.get(&k_other_policy), None);
        let state = cache.inner.lock().unwrap();
        assert_eq!(state.entries.len(), state.by_seq.len());
    }
}
