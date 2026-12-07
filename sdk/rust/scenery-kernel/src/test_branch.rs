use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use hyper::{HeaderMap, StatusCode};
use serde_json::json;
use tokio_postgres::NoTls;
use url::Url;

use crate::host::{Fault, Host, Reply, json_reply};
use crate::process::random_hex;

pub(crate) const TEST_BRANCH_HEADER: &str = "x-scenery-test-branch";
pub(crate) const TEST_BRANCH_COOKIE: &str = "scenery_test_branch";

#[derive(Clone, Debug)]
struct BranchEntry {
    db_name: String,
    url: String,
}

#[derive(Clone, Default)]
pub(crate) struct TestBranches {
    entries: Arc<Mutex<HashMap<String, BranchEntry>>>,
    template_lock: Arc<tokio::sync::Mutex<()>>,
}

impl TestBranches {
    pub(crate) fn new() -> Self {
        Self::default()
    }

    pub(crate) fn resolve_url(&self, branch_id: &str) -> Option<String> {
        let trimmed = branch_id.trim();
        if trimmed.is_empty() {
            return None;
        }
        self.entries
            .lock()
            .expect("test branches mutex")
            .get(trimmed)
            .map(|entry| entry.url.clone())
    }

    #[cfg(test)]
    pub(crate) fn insert_for_test(&self, branch_id: &str, db_name: &str, url: &str) {
        self.entries.lock().expect("test branches mutex").insert(
            branch_id.to_owned(),
            BranchEntry {
                db_name: db_name.to_owned(),
                url: url.to_owned(),
            },
        );
    }

    pub(crate) async fn create(&self) -> Result<(String, String), Fault> {
        let base_url = crate::plan::resolve_app_database_url()
            .map_err(|_| Fault::new(503, "unavailable", "DATABASE_URL is not configured"))?;
        let parsed = Url::parse(&base_url)
            .map_err(|_| Fault::new(500, "internal", "invalid DATABASE_URL"))?;
        let source_db = parsed.path().trim_matches('/').to_owned();
        if source_db.is_empty() || !is_safe_pg_ident(&source_db) {
            return Err(Fault::new(
                500,
                "internal",
                "DATABASE_URL must target a valid PostgreSQL database name",
            ));
        }
        let suffix = random_hex::<6>().map_err(Fault::internal)?;
        let branch_id = format!("tb_{suffix}");
        let branch_db = format!("scenery_{branch_id}");
        let template_db = format!("{source_db}__scenery_tpl");

        let admin_url = replace_db_path(&parsed, "postgres")?;
        let branch_url = replace_db_path(&parsed, &branch_db)?;

        let (client, conn) = tokio_postgres::connect(&admin_url, NoTls)
            .await
            .map_err(Fault::internal)?;
        tokio::spawn(async move {
            let _ = conn.await;
        });

        // Ensure an idle template snapshot exists so concurrent test branches
        // clone in milliseconds without contending on active dev connections.
        {
            let _guard = self.template_lock.lock().await;
            let tpl_exists: bool = client
                .query_one(
                    "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)",
                    &[&template_db],
                )
                .await
                .map_err(Fault::internal)?
                .get(0);
            if !tpl_exists {
                let _ = client
                    .execute(
                        "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()",
                        &[&source_db],
                    )
                    .await;
                let create_tpl = format!(
                    r#"CREATE DATABASE "{template_db}" WITH TEMPLATE "{source_db}""#
                );
                client
                    .batch_execute(&create_tpl)
                    .await
                    .map_err(Fault::internal)?;
            }
        }

        let create_branch = format!(
            r#"CREATE DATABASE "{branch_db}" WITH TEMPLATE "{template_db}""#
        );
        client
            .batch_execute(&create_branch)
            .await
            .map_err(Fault::internal)?;

        self.entries.lock().expect("test branches mutex").insert(
            branch_id.clone(),
            BranchEntry {
                db_name: branch_db.clone(),
                url: branch_url,
            },
        );
        Ok((branch_id, branch_db))
    }

    pub(crate) async fn delete(&self, branch_id: &str) -> Result<bool, Fault> {
        let trimmed = branch_id.trim();
        let entry = self
            .entries
            .lock()
            .expect("test branches mutex")
            .remove(trimmed);
        let Some(entry) = entry else {
            return Ok(false);
        };
        let base_url = crate::plan::resolve_app_database_url()
            .map_err(|_| Fault::new(503, "unavailable", "DATABASE_URL is not configured"))?;
        let parsed = Url::parse(&base_url)
            .map_err(|_| Fault::new(500, "internal", "invalid DATABASE_URL"))?;
        let admin_url = replace_db_path(&parsed, "postgres")?;
        let (client, conn) = tokio_postgres::connect(&admin_url, NoTls)
            .await
            .map_err(Fault::internal)?;
        tokio::spawn(async move {
            let _ = conn.await;
        });
        let _ = client
            .execute(
                "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()",
                &[&entry.db_name],
            )
            .await;
        let drop_sql = format!(r#"DROP DATABASE IF EXISTS "{}""#, entry.db_name);
        client.batch_execute(&drop_sql).await.map_err(Fault::internal)?;
        Ok(true)
    }
}

/// Extracts `X-Scenery-Test-Branch` header (or `scenery_test_branch` cookie)
/// from an incoming HTTP request. Only called in development mode.
pub(crate) fn extract_branch_id(headers: &HeaderMap) -> Option<String> {
    if let Some(value) = headers
        .get(TEST_BRANCH_HEADER)
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|v| !v.is_empty())
    {
        return Some(value.to_owned());
    }
    for cookie_header in headers.get_all("cookie") {
        let Ok(raw) = cookie_header.to_str() else {
            continue;
        };
        for part in raw.split(';') {
            let Some((k, v)) = part.trim().split_once('=') else {
                continue;
            };
            if k.trim() == TEST_BRANCH_COOKIE {
                let trimmed = v.trim();
                if !trimmed.is_empty() {
                    return Some(trimmed.to_owned());
                }
            }
        }
    }
    None
}

pub(crate) async fn serve_create(host: &Host) -> Result<Reply, Fault> {
    if !host.development {
        return Err(Fault::new(404, "not_found", "not found"));
    }
    let (branch_id, database) = host.test_branches.create().await?;
    Ok(json_reply(
        StatusCode::CREATED,
        &json!({
            "branch_id": branch_id,
            "database": database,
            "header": TEST_BRANCH_HEADER,
            "cookie": TEST_BRANCH_COOKIE,
        }),
    ))
}

pub(crate) async fn serve_delete(host: &Host, branch_id: &str) -> Result<Reply, Fault> {
    if !host.development {
        return Err(Fault::new(404, "not_found", "not found"));
    }
    let deleted = host.test_branches.delete(branch_id).await?;
    if !deleted {
        return Err(Fault::new(404, "not_found", "test branch not found"));
    }
    Ok(json_reply(
        StatusCode::OK,
        &json!({ "deleted": true, "branch_id": branch_id }),
    ))
}

fn replace_db_path(base: &Url, db_name: &str) -> Result<String, Fault> {
    let mut cloned = base.clone();
    cloned.set_path(&format!("/{db_name}"));
    Ok(cloned.to_string())
}

fn is_safe_pg_ident(name: &str) -> bool {
    !name.is_empty()
        && name.len() <= 48
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'-')
}

#[cfg(test)]
mod tests {
    use super::*;
    use hyper::header::HeaderValue;

    #[test]
    fn extract_branch_id_prefers_header_and_falls_back_to_cookie() {
        let mut headers = HeaderMap::new();
        assert_eq!(extract_branch_id(&headers), None);

        headers.insert(
            "cookie",
            HeaderValue::from_static("session=abc; scenery_test_branch=tb_cookie123; theme=dark"),
        );
        assert_eq!(
            extract_branch_id(&headers).as_deref(),
            Some("tb_cookie123")
        );

        headers.insert(TEST_BRANCH_HEADER, HeaderValue::from_static("tb_header456"));
        assert_eq!(
            extract_branch_id(&headers).as_deref(),
            Some("tb_header456")
        );
    }

    #[test]
    fn test_branches_registry_resolves_inserted_urls() {
        let registry = TestBranches::new();
        assert_eq!(registry.resolve_url("tb_missing"), None);
        registry.insert_for_test(
            "tb_abc",
            "scenery_tb_abc",
            "postgres://postgres@127.0.0.1:5432/scenery_tb_abc",
        );
        assert_eq!(
            registry.resolve_url("tb_abc").as_deref(),
            Some("postgres://postgres@127.0.0.1:5432/scenery_tb_abc")
        );
    }
}
