//! A bounded pool of application database sessions for request-scoped work.

use std::ops::{Deref, DerefMut};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use anyhow::{Context, Result};
use tokio::sync::{OwnedSemaphorePermit, Semaphore};
use tokio::task::JoinHandle;
use tokio_postgres::Client;

/// The Go runtime's ceiling for the same routes (`SetMaxOpenConns(10)`).
pub(crate) const SESSIONS: usize = 10;
const ACQUIRE_TIMEOUT: Duration = Duration::from_secs(5);

type Idle<C = Client> = Arc<Mutex<Vec<(C, JoinHandle<()>)>>>;

pub(crate) trait PoolClient {
    fn is_closed(&self) -> bool;
}

impl PoolClient for Client {
    fn is_closed(&self) -> bool {
        Client::is_closed(self)
    }
}

/// Hands out at most `SESSIONS` database sessions at a time and keeps the
/// idle ones open, so an unauthenticated request can neither open a backend
/// of its own nor exhaust the database's connection limit.
pub(crate) struct Pool<C: PoolClient = Client> {
    permits: Arc<Semaphore>,
    idle: Idle<C>,
}

impl<C: PoolClient> Clone for Pool<C> {
    fn clone(&self) -> Self {
        Self {
            permits: Arc::clone(&self.permits),
            idle: Arc::clone(&self.idle),
        }
    }
}

impl Pool<Client> {
    pub(crate) fn new() -> Self {
        Self::with_capacity(SESSIONS)
    }

    /// Waits briefly for a free session. Saturation is an error for the
    /// caller to report as unavailable, never an unbounded queue.
    pub(crate) async fn acquire(&self) -> Result<Session> {
        let permit = tokio::time::timeout(ACQUIRE_TIMEOUT, self.permits.clone().acquire_owned())
            .await
            .context("application database sessions are exhausted")??;
        let reused = loop {
            match self.idle.lock().expect("session pool").pop() {
                Some((client, driver)) if !client.is_closed() => break Some((client, driver)),
                Some(_) => {}
                None => break None,
            }
        };
        let (client, driver) = match reused {
            Some(session) => session,
            None => crate::durable::connect().await?,
        };
        Ok(Session {
            session: Some((client, driver)),
            idle: self.idle.clone(),
            reusable: true,
            _permit: permit,
        })
    }
}

impl<C: PoolClient> Pool<C> {
    pub(crate) fn with_capacity(capacity: usize) -> Self {
        Self {
            permits: Arc::new(Semaphore::new(capacity.max(1))),
            idle: Arc::new(Mutex::new(Vec::new())),
        }
    }

    #[cfg(test)]
    fn idle(&self) -> usize {
        self.idle.lock().expect("session pool").len()
    }
}

/// One checked-out session. Dropping it returns the session to the pool,
/// unless it still holds state that only closing the session releases.
pub(crate) struct Session<C: PoolClient = Client> {
    session: Option<(C, JoinHandle<()>)>,
    idle: Idle<C>,
    reusable: bool,
    _permit: OwnedSemaphorePermit,
}

impl<C: PoolClient> Session<C> {
    /// Marks session-level state, such as an advisory lock or in-flight
    /// transaction. A request that is dropped while holding it closes the
    /// session instead of returning it to the idle pool.
    pub(crate) fn hold_session_state(&mut self) {
        self.reusable = false;
    }

    /// Marks the session non-reusable so dropping it closes and aborts the
    /// underlying connection instead of returning a busy/timed-out connection
    /// to the idle pool.
    pub(crate) fn discard(&mut self) {
        self.reusable = false;
    }

    /// Marks the session clean again after a transaction or timed query
    /// completes cleanly.
    pub(crate) fn mark_reusable(&mut self) {
        self.reusable = true;
    }
}

impl Session<Client> {
    /// Releases every session-level lock so the session can be reused. A
    /// session that fails to release them is closed instead.
    pub(crate) async fn release_session_state(&mut self) -> Result<()> {
        if !self.reusable {
            self.execute("SELECT pg_advisory_unlock_all()", &[]).await?;
            self.reusable = true;
        }
        Ok(())
    }
}

impl<C: PoolClient> Deref for Session<C> {
    type Target = C;

    fn deref(&self) -> &C {
        &self.session.as_ref().expect("session is checked out").0
    }
}

impl<C: PoolClient> DerefMut for Session<C> {
    fn deref_mut(&mut self) -> &mut C {
        &mut self.session.as_mut().expect("session is checked out").0
    }
}

impl<C: PoolClient> Drop for Session<C> {
    fn drop(&mut self) {
        let Some((client, driver)) = self.session.take() else {
            return;
        };
        if self.reusable && !client.is_closed() {
            self.idle
                .lock()
                .expect("session pool")
                .push((client, driver));
        } else {
            // Ending the connection is what releases its session state.
            driver.abort();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicBool, Ordering};

    struct FakeClient;

    impl PoolClient for FakeClient {
        fn is_closed(&self) -> bool {
            false
        }
    }

    struct AbortGuard(Arc<AtomicBool>);

    impl Drop for AbortGuard {
        fn drop(&mut self) {
            self.0.store(true, Ordering::Release);
        }
    }

    #[tokio::test]
    async fn discard_prevents_returning_session_to_pool_and_aborts_driver() {
        let pool: Pool<FakeClient> = Pool::with_capacity(2);

        // Normal reusable session returns to the idle pool on drop.
        let reusable_aborted = Arc::new(AtomicBool::new(false));
        let guard = AbortGuard(reusable_aborted.clone());
        let reusable_driver = tokio::spawn(async move {
            let _guard = guard;
            std::future::pending::<()>().await;
        });
        let permit = pool.permits.clone().acquire_owned().await.unwrap();
        let reusable = Session {
            session: Some((FakeClient, reusable_driver)),
            idle: pool.idle.clone(),
            reusable: true,
            _permit: permit,
        };
        drop(reusable);
        assert_eq!(pool.idle(), 1);
        assert!(!reusable_aborted.load(Ordering::Acquire));

        // Discarded session (e.g. after a query timeout) must NOT return to
        // the idle pool and must abort its background connection driver.
        let discarded_aborted = Arc::new(AtomicBool::new(false));
        let guard = AbortGuard(discarded_aborted.clone());
        let discarded_driver = tokio::spawn(async move {
            let _guard = guard;
            std::future::pending::<()>().await;
        });
        let permit = pool.permits.clone().acquire_owned().await.unwrap();
        let mut timed_out_session = Session {
            session: Some((FakeClient, discarded_driver)),
            idle: pool.idle.clone(),
            reusable: true,
            _permit: permit,
        };
        let timed_out = tokio::time::timeout(
            Duration::from_millis(5),
            std::future::pending::<()>(),
        )
        .await;
        assert!(timed_out.is_err());
        timed_out_session.discard();
        drop(timed_out_session);
        // Yield so the aborted driver task runs its drop guard.
        for _ in 0..10 {
            if discarded_aborted.load(Ordering::Acquire) {
                break;
            }
            tokio::task::yield_now().await;
        }
        assert_eq!(pool.idle(), 1, "discarded session must not be returned to idle pool");
        assert!(
            discarded_aborted.load(Ordering::Acquire),
            "discarded session must abort its connection driver"
        );

        // Clean up the pooled reusable driver so no background task leaks.
        for (_, driver) in pool.idle.lock().expect("session pool").drain(..) {
            driver.abort();
        }
    }

    /// Runs against `DATABASE_URL`, like the browser authentication probe.
    #[tokio::test]
    #[ignore = "requires a local PostgreSQL database in DATABASE_URL"]
    async fn sessions_are_bounded_reused_and_closed_while_holding_locks() -> Result<()> {
        let pool = Pool::new();
        async fn backend(session: &Session) -> Result<i32> {
            let row = session.query_one("SELECT pg_backend_pid()", &[]).await?;
            Ok(row.get(0))
        }
        let first = pool.acquire().await?;
        let pid = backend(&first).await?;
        drop(first);
        assert_eq!(pool.idle(), 1);
        let mut again = pool.acquire().await?;
        assert_eq!(backend(&again).await?, pid, "an idle session is reused");

        // A session dropped while it holds an advisory lock is closed, so
        // the lock cannot leak to the next request.
        again
            .execute(
                "SELECT pg_advisory_lock(hashtextextended('pool-test', 0))",
                &[],
            )
            .await?;
        again.hold_session_state();
        drop(again);
        assert_eq!(pool.idle(), 0);
        let mut next = pool.acquire().await?;
        assert_ne!(backend(&next).await?, pid);
        let free: bool = next
            .query_one(
                "SELECT pg_try_advisory_lock(hashtextextended('pool-test', 0))",
                &[],
            )
            .await?
            .get(0);
        assert!(free, "the dropped session released its lock");
        next.hold_session_state();
        next.release_session_state().await?;
        drop(next);
        assert_eq!(pool.idle(), 1);

        // The pool never opens more than its ceiling.
        let mut held = Vec::new();
        for _ in 0..SESSIONS {
            held.push(pool.acquire().await?);
        }
        assert!(
            tokio::time::timeout(Duration::from_millis(100), pool.acquire())
                .await
                .is_err(),
            "an eleventh session must wait"
        );
        Ok(())
    }
}
