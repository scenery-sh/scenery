use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

const MAX_CACHE_ENTRIES: usize = 16_384;
const MAX_CACHE_TTL: Duration = Duration::from_secs(300);

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub(crate) struct AuthzCacheKey {
    pub binding_address: String,
    pub operation: String,
    pub tenant_id: String,
    pub principal_id: String,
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
    generation: u64,
    entries: HashMap<AuthzCacheKey, CacheEntry>,
    /// Strictly synchronized FIFO eviction index (`by_seq.len() == entries.len()`).
    by_seq: BTreeMap<u64, AuthzCacheKey>,
    /// Index from `(tenant_id, event_name)` to cached keys for fast invalidation.
    by_event: HashMap<(String, String), HashSet<AuthzCacheKey>>,
}

/// Bounded Host-side cache for declarative resource-level authorization hooks
/// (`authorization.check`). Supports TTL expiry, domain-event invalidation,
/// generation-checked writes to prevent stale in-flight restores, and
/// immediate invalidation on organization membership/role changes.
#[derive(Clone)]
pub(crate) struct AuthzCache {
    inner: Arc<Mutex<CacheState>>,
}

impl AuthzCache {
    pub(crate) fn new() -> Self {
        Self {
            inner: Arc::new(Mutex::new(CacheState {
                next_seq: 0,
                generation: 0,
                entries: HashMap::new(),
                by_seq: BTreeMap::new(),
                by_event: HashMap::new(),
            })),
        }
    }

    pub(crate) fn current_generation(&self) -> u64 {
        self.inner.lock().expect("authz cache lock").generation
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

    /// Inserts a decision only if no invalidation occurred since `started_gen`.
    /// Returns `true` when the cache state remained fresh, or `false` if a
    /// concurrent invalidation raced with the in-flight check.
    pub(crate) fn insert_if_fresh(
        &self,
        key: AuthzCacheKey,
        allowed: bool,
        ttl: Duration,
        invalidate_on: &[String],
        started_gen: u64,
    ) -> bool {
        let mut state = self.inner.lock().expect("authz cache lock");
        if state.generation != started_gen {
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
        state.generation = state.generation.wrapping_add(1);
        if let Some(keys) = state
            .by_event
            .remove(&(tenant_id.to_owned(), event_name.to_owned()))
        {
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
        state.generation = state.generation.wrapping_add(1);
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
                let idx_key = (key.tenant_id.clone(), ev);
                if let Some(set) = state.by_event.get_mut(&idx_key) {
                    set.remove(key);
                    if set.is_empty() {
                        state.by_event.remove(&idx_key);
                    }
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn key(binding: &str, tenant: &str, user: &str, res: &str) -> AuthzCacheKey {
        AuthzCacheKey {
            binding_address: binding.into(),
            operation: "projects/operation/check_access".into(),
            tenant_id: tenant.into(),
            principal_id: user.into(),
            resource_id: res.into(),
            action: "read".into(),
        }
    }

    #[test]
    fn caches_decisions_separates_policies_and_rejects_stale_inflight_writes() {
        let cache = AuthzCache::new();
        let k1 = key("orders/binding/a", "t1", "u1", "proj-1");
        let k_other_policy = key("orders/binding/b", "t1", "u1", "proj-1");
        let k2 = key("orders/binding/a", "t2", "u1", "proj-1");
        let events = vec!["project.membership_changed".to_owned()];

        let g0 = cache.current_generation();
        assert!(cache.insert_if_fresh(k1.clone(), true, Duration::from_secs(30), &events, g0));
        assert!(cache.insert_if_fresh(
            k_other_policy.clone(),
            true,
            Duration::from_secs(30),
            &[],
            g0
        ));
        assert!(cache.insert_if_fresh(k2.clone(), true, Duration::from_secs(30), &events, g0));

        // Event invalidation is strictly tenant-scoped and policy-scoped.
        let inflight_gen = cache.current_generation();
        cache.invalidate_tenant_event("t1", "project.membership_changed");
        assert_eq!(cache.get(&k1), None);
        assert_eq!(cache.get(&k_other_policy), Some(true));
        assert_eq!(cache.get(&k2), Some(true));

        // Stale in-flight check that started before invalidation cannot repopulate cache.
        assert!(!cache.insert_if_fresh(
            k1.clone(),
            true,
            Duration::from_secs(30),
            &events,
            inflight_gen
        ));
        assert_eq!(cache.get(&k1), None);

        // Member invalidation drops all entries for (user, tenant) and keeps by_seq synchronized.
        cache.invalidate_member("u1", "t2");
        assert_eq!(cache.get(&k2), None);
        let state = cache.inner.lock().unwrap();
        assert_eq!(state.entries.len(), state.by_seq.len());
    }
}
