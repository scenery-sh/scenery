use std::collections::{HashMap, HashSet, VecDeque};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

const MAX_CACHE_ENTRIES: usize = 16_384;
const MAX_CACHE_TTL: Duration = Duration::from_secs(300);

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub(crate) struct AuthzCacheKey {
    pub operation: String,
    pub tenant_id: String,
    pub principal_id: String,
    pub resource_id: String,
    pub action: String,
}

struct CacheEntry {
    allowed: bool,
    expires_at: Instant,
    events: Vec<String>,
}

struct CacheState {
    entries: HashMap<AuthzCacheKey, CacheEntry>,
    order: VecDeque<AuthzCacheKey>,
    /// Index from `(tenant_id, event_name)` to cached keys for fast invalidation.
    by_event: HashMap<(String, String), HashSet<AuthzCacheKey>>,
}

/// Bounded Host-side cache for declarative resource-level authorization hooks
/// (`authorization.check`). Supports TTL expiry, domain-event invalidation,
/// and immediate invalidation on organization membership/role changes.
#[derive(Clone)]
pub(crate) struct AuthzCache {
    inner: Arc<Mutex<CacheState>>,
}

impl AuthzCache {
    pub(crate) fn new() -> Self {
        Self {
            inner: Arc::new(Mutex::new(CacheState {
                entries: HashMap::new(),
                order: VecDeque::new(),
                by_event: HashMap::new(),
            })),
        }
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

    pub(crate) fn insert(
        &self,
        key: AuthzCacheKey,
        allowed: bool,
        ttl: Duration,
        invalidate_on: &[String],
    ) {
        let ttl = ttl.min(MAX_CACHE_TTL);
        if ttl.is_zero() {
            return;
        }
        let mut state = self.inner.lock().expect("authz cache lock");
        if state.entries.contains_key(&key) {
            Self::remove_locked(&mut state, &key);
        }
        while state.entries.len() >= MAX_CACHE_ENTRIES {
            let Some(oldest) = state.order.pop_front() else {
                break;
            };
            Self::remove_locked(&mut state, &oldest);
        }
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
        state.order.push_back(key.clone());
        state.entries.insert(
            key,
            CacheEntry {
                allowed,
                expires_at: Instant::now() + ttl,
                events,
            },
        );
    }

    pub(crate) fn invalidate_tenant_event(&self, tenant_id: &str, event_name: &str) {
        if tenant_id.is_empty() || event_name.is_empty() {
            return;
        }
        let mut state = self.inner.lock().expect("authz cache lock");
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

    fn key(tenant: &str, user: &str, res: &str) -> AuthzCacheKey {
        AuthzCacheKey {
            operation: "projects/operation/check_access".into(),
            tenant_id: tenant.into(),
            principal_id: user.into(),
            resource_id: res.into(),
            action: "read".into(),
        }
    }

    #[test]
    fn caches_decisions_and_invalidates_by_event_and_member() {
        let cache = AuthzCache::new();
        let k1 = key("t1", "u1", "proj-1");
        let k2 = key("t2", "u1", "proj-1");
        let events = vec!["project.membership_changed".to_owned()];

        cache.insert(k1.clone(), true, Duration::from_secs(30), &events);
        cache.insert(k2.clone(), true, Duration::from_secs(30), &events);
        assert_eq!(cache.get(&k1), Some(true));
        assert_eq!(cache.get(&k2), Some(true));

        // Event invalidation is strictly tenant-scoped.
        cache.invalidate_tenant_event("t1", "project.membership_changed");
        assert_eq!(cache.get(&k1), None);
        assert_eq!(cache.get(&k2), Some(true));

        // Member invalidation drops all entries for (user, tenant).
        cache.invalidate_member("u1", "t2");
        assert_eq!(cache.get(&k2), None);
    }
}
