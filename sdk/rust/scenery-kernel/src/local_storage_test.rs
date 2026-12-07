use super::*;
use bytes::Bytes;
use http_body_util::{Empty, Full};
use hyper::header::HeaderValue;
use hyper::service::service_fn;
use hyper_util::rt::TokioIo;
use tokio::net::TcpListener;
use tokio_util::sync::CancellationToken;

#[test]
fn metadata_and_references_are_limited_by_their_stored_encoding() {
    let headers = |note: &str| {
        let raw = format!(r#"{{"note":"{note}"}}"#);
        let mut headers = HeaderMap::new();
        let value = HeaderValue::from_str(&values::base64url(raw.as_bytes())).unwrap();
        headers.insert("x-storage-metadata", value);
        headers
    };
    let stored = user_metadata(&headers(&"a".repeat(11_000))).ok().flatten();
    assert_eq!(stored.unwrap()["note"].as_str().map(str::len), Some(11_000));
    // 11 KiB on the wire, 66 KiB once every `<` is stored as `\u003c`.
    let escaping = "<".repeat(11_000);
    let Err(fault) = user_metadata(&headers(&escaping)) else {
        panic!("metadata beyond the stored limit was accepted");
    };
    assert_eq!(fault.status, StatusCode::BAD_REQUEST);
    // Such a reference could be published but never read again.
    let reference = json!({"object": {"metadata": {"note": escaping}}});
    assert!(values::encode(&reference).len() > RECORD_LIMIT);
    assert!(encode_reference(&reference).is_err());
    assert!(encode_reference(&json!({"object": {"metadata": {"note": "a"}}})).is_ok());
}

fn setup_local_store(root: &Path) -> Result<(Value, Value)> {
    let generation_id = "0123456789abcdef0123456789abcdef";
    let incarnation = "fedcba9876543210fedcba9876543210";
    let uid = rustix::process::getuid().as_raw();
    let binding = json!({
        "app_id": "app",
        "app_root": root,
        "worktree_key": "main",
        "user_id": uid,
        "managed": true,
    });
    let gen_dir = root.join("generations").join(generation_id);
    std::fs::create_dir_all(gen_dir.join("staging"))?;
    std::fs::File::create(root.join("mutation.lock"))?;
    std::fs::File::create(root.join("maintenance.lock"))?;
    write_private_json(
        &root.join("owner.json"),
        &json!({
            "kind": "scenery.storage.owner",
            "state": "ready",
            "generation": generation_id,
            "incarnation": incarnation,
            "binding": binding,
        }),
    )?;
    write_private_json(
        &gen_dir.join("generation.json"),
        &json!({
            "kind": "scenery.storage.generation",
            "generation": generation_id,
            "incarnation": incarnation,
            "binding": binding,
        }),
    )?;
    set_private_tree(root)?;
    let config = json!({
        "namespace": {
            "root": root,
            "binding": binding,
            "incarnation": incarnation,
        }
    });
    let store = json!({
        "kind": "local",
        "root": root,
        "access": "read_write",
        "tenant_scoped": false,
        "max_object_bytes": 1024 * 1024,
    });
    Ok((config, store))
}

fn write_private_json(path: &Path, value: &Value) -> Result<()> {
    use std::os::unix::fs::OpenOptionsExt;
    let mut file = std::fs::OpenOptions::new()
        .create(true)
        .truncate(true)
        .write(true)
        .mode(0o600)
        .open(path)?;
    file.write_all(values::encode(value).as_bytes())?;
    Ok(())
}

fn set_private_tree(path: &Path) -> Result<()> {
    use std::os::unix::fs::PermissionsExt;
    for entry in std::fs::read_dir(path)? {
        let entry = entry?;
        let child = entry.path();
        if entry.file_type()?.is_dir() {
            set_private_tree(&child)?;
        } else {
            std::fs::set_permissions(&child, std::fs::Permissions::from_mode(0o600))?;
        }
    }
    std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o700))?;
    Ok(())
}

async fn local_request(
    request: Request<Incoming>,
    config: &Value,
    store: &Value,
    key: Option<&str>,
    recursive: bool,
    query: &BTreeMap<String, Vec<String>>,
) -> Result<Reply, Fault> {
    serve(
        request,
        Selection {
            config,
            store,
            name: "files",
            tenant: "",
            key,
            recursive,
            query,
            quota: crate::storage::resolve_quota(store, None),
            quota_tracker: None,
            db: None,
        },
    )
    .await
}

async fn into_incoming(
    method: Method,
    body: Bytes,
    headers: &[(&str, &str)],
) -> Result<Request<Incoming>> {
    let listener = TcpListener::bind("127.0.0.1:0").await?;
    let addr = listener.local_addr()?;
    let (tx, rx) = tokio::sync::oneshot::channel();
    let server = tokio::spawn(async move {
        let (socket, _) = listener.accept().await.unwrap();
        let tx = std::sync::Mutex::new(Some(tx));
        let service = service_fn(move |req: Request<Incoming>| {
            if let Some(tx) = tx.lock().unwrap().take() {
                let _ = tx.send(req);
            }
            async { Ok::<_, std::convert::Infallible>(empty(StatusCode::OK)) }
        });
        let _ = hyper::server::conn::http1::Builder::new()
            .serve_connection(TokioIo::new(socket), service)
            .await;
    });
    let stream = tokio::net::TcpStream::connect(addr).await?;
    let (mut sender, conn) = hyper::client::conn::http1::handshake(TokioIo::new(stream)).await?;
    tokio::spawn(conn);
    let mut builder = Request::builder().method(method).uri("http://localhost/");
    for (name, value) in headers {
        builder = builder.header(*name, *value);
    }
    let req = builder.body(Full::new(body))?;
    let _ = sender.send_request(req).await;
    let incoming = rx.await?;
    server.abort();
    Ok(incoming)
}

#[tokio::test]
async fn delete_prefix_removes_matching_objects_and_enforces_rules() -> Result<()> {
    let dir = tempfile::tempdir()?;
    let root = dir.path().canonicalize()?;
    let (config, store) = setup_local_store(&root)?;
    let query = BTreeMap::new();

    for (key, body) in [
        ("keep.txt", "keep"),
        ("tmp/a.txt", "one"),
        ("tmp/nested/b.txt", "two"),
    ] {
        let req = into_incoming(Method::PUT, Bytes::from_static(body.as_bytes()), &[]).await?;
        let reply = local_request(req, &config, &store, Some(key), false, &query)
            .await
            .map_err(|f| anyhow::anyhow!("put failed: {}", f.code))?;
        assert_eq!(reply.status(), StatusCode::CREATED);
    }

    // Conditionals are rejected on prefix delete.
    let bad = into_incoming(Method::DELETE, Bytes::new(), &[("if-match", "\"x\"")]).await?;
    let err = local_request(bad, &config, &store, Some("tmp/"), true, &query)
        .await
        .unwrap_err();
    assert_eq!(err.status, StatusCode::BAD_REQUEST);

    // Read-only stores reject mutations.
    let mut ro = store.clone();
    ro["access"] = json!("read_only");
    let req = into_incoming(Method::DELETE, Bytes::new(), &[]).await?;
    let err = local_request(req, &config, &ro, Some("tmp/"), true, &query)
        .await
        .unwrap_err();
    assert_eq!(err.status, StatusCode::FORBIDDEN);

    // Deleting `tmp/` removes only matching keys.
    let req = into_incoming(Method::DELETE, Bytes::new(), &[]).await?;
    let reply = local_request(req, &config, &store, Some("tmp/"), true, &query)
        .await
        .map_err(|f| anyhow::anyhow!("delete prefix failed: {}", f.code))?;
    assert_eq!(reply.status(), StatusCode::NO_CONTENT);

    let list_req = into_incoming(Method::GET, Bytes::new(), &[]).await?;
    let list_reply = local_request(list_req, &config, &store, None, false, &query)
        .await
        .map_err(|f| anyhow::anyhow!("list failed: {}", f.code))?;
    let listed: Value =
        serde_json::from_slice(&list_reply.into_body().collect().await?.to_bytes())?;
    let keys: Vec<_> = listed["objects"]
        .as_array()
        .unwrap()
        .iter()
        .map(|o| o["key"].as_str().unwrap())
        .collect();
    assert_eq!(keys, ["keep.txt"]);

    // Deleting empty prefix `""` empties the partition and stays idempotent.
    let req = into_incoming(Method::DELETE, Bytes::new(), &[]).await?;
    let reply = local_request(req, &config, &store, Some(""), true, &query)
        .await
        .map_err(|f| anyhow::anyhow!("delete all failed: {}", f.code))?;
    assert_eq!(reply.status(), StatusCode::NO_CONTENT);
    let req = into_incoming(Method::DELETE, Bytes::new(), &[]).await?;
    let reply = local_request(req, &config, &store, Some(""), true, &query)
        .await
        .map_err(|f| anyhow::anyhow!("repeat delete failed: {}", f.code))?;
    assert_eq!(reply.status(), StatusCode::NO_CONTENT);

    Ok(())
}

#[tokio::test]
async fn scoped_body_drops_storage_stream_and_releases_maintenance_lock_on_cancel() -> Result<()> {
    let dir = tempfile::tempdir()?;
    let root = dir.path().canonicalize()?;
    let (config, store) = setup_local_store(&root)?;
    let query = BTreeMap::new();

    let put_req = into_incoming(Method::PUT, Bytes::from_static(b"hello world"), &[]).await?;
    let put_reply = local_request(put_req, &config, &store, Some("blob.bin"), false, &query)
        .await
        .map_err(|f| anyhow::anyhow!("put failed: {}", f.code))?;
    assert_eq!(put_reply.status(), StatusCode::CREATED);

    let get_req = into_incoming(Method::GET, Bytes::new(), &[]).await?;
    let reply = local_request(get_req, &config, &store, Some("blob.bin"), false, &query)
        .await
        .map_err(|f| anyhow::anyhow!("get failed: {}", f.code))?;
    let cancel = CancellationToken::new();
    let _body = crate::transport::ScopedBody::boxed(
        reply.into_body(),
        cancel.clone(),
        tokio::time::Instant::now() + Duration::from_secs(30),
    );

    // While `_body` is unread and active, `maintenance.lock` stays held shared.
    let root_dir = File::from(fs::open(
        &root,
        OFlags::DIRECTORY | OFlags::NOFOLLOW | OFlags::CLOEXEC,
        Mode::empty(),
    )?);
    let maint = open_file(&root_dir, Path::new("maintenance.lock"), OFlags::RDWR)?;
    assert_eq!(
        fs::flock(&maint, FlockOperation::NonBlockingLockExclusive),
        Err(Errno::AGAIN)
    );

    // Cancelling the scope immediately drops the inner storage stream without polling `_body`.
    cancel.cancel();
    tokio::time::timeout(Duration::from_secs(1), async {
        while fs::flock(&maint, FlockOperation::NonBlockingLockExclusive).is_err() {
            tokio::time::sleep(Duration::from_millis(5)).await;
        }
    })
    .await?;
    let _ = Empty::<Bytes>::new();
    Ok(())
}

#[tokio::test]
async fn finalize_staged_file_propagates_deferred_write_error_and_size_mismatch() -> Result<()> {
    let dir = tempfile::tempdir()?;
    let path = dir.path().join("staged.bin");
    std::fs::write(&path, b"")?;

    // Writing to a read-only tokio::fs::File defers EBADF until flush(); bare sync_all() drops it.
    let ro_std = std::fs::OpenOptions::new().read(true).open(&path)?;
    let mut ro = tokio::fs::File::from_std(ro_std);
    let write_res = ro.write_all(b"payload").await;
    if write_res.is_ok() {
        let finalized = finalize_staged_file(&mut ro, 7).await;
        assert!(
            finalized.is_err(),
            "finalize_staged_file must propagate deferred write failure"
        );
    }

    // Matching size passes; mismatched expected size fails before publish.
    let rw_std = std::fs::OpenOptions::new()
        .read(true)
        .write(true)
        .truncate(true)
        .open(&path)?;
    let mut rw = tokio::fs::File::from_std(rw_std);
    rw.write_all(b"1234").await?;
    assert!(finalize_staged_file(&mut rw, 4).await.is_ok());
    assert!(finalize_staged_file(&mut rw, 8).await.is_err());
    Ok(())
}

#[tokio::test]
async fn read_direct_object_bytes_reads_and_enforces_limit_and_binding() -> Result<()> {
    let dir = tempfile::tempdir()?;
    let root = dir.path().canonicalize()?;
    let (mut config, store) = setup_local_store(&root)?;
    config["stores"] = json!({"files": store});

    let query = std::collections::BTreeMap::new();
    let payload = Bytes::from_static(b"hello-mcp-object-stream");
    let put_req = into_incoming(Method::PUT, payload.clone(), &[]).await?;
    let put_reply = local_request(put_req, &config, &store, Some("docs/a.txt"), false, &query)
        .await
        .map_err(|f| anyhow::anyhow!("put failed: {}", f.code))?;
    assert_eq!(put_reply.status(), StatusCode::CREATED);

    let service: crate::plan::Service = serde_json::from_value(json!({
        "Address": "drive/service/drive", "Module": "drive", "Name": "drive",
        "Process": "worker-drive", "Runtime": "go",
        "Operations": {}, "Clients": {}, "Bindings": [], "Durable": {}, "Schedules": [],
        "Stores": {"storage": "files"},
    }))?;
    let generation = std::sync::Arc::new(crate::supervisor::Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "c".into(),
            implementation_revision: "i".into(),
            build_input_digest: "d".into(),
            go_target: "w".into(),
        },
        workers: Default::default(),
        retired: CancellationToken::new(),
    });
    let call = crate::host::Call::new(
        generation,
        &HeaderMap::new(),
        "MCP",
        "drive__download",
        Duration::from_secs(5),
    )?;
    let obj_ref = scenery_wire::ObjectRef {
        store: "storage".into(),
        key: "docs/a.txt".into(),
        tenant_id: None,
        cache_control: None,
        content_disposition: None,
        content_type: None,
    };

    let bytes = crate::storage::read_direct_object_bytes_with_config(
        &config, &service, &call, &obj_ref, 1024,
    )
    .await
    .map_err(|f| anyhow::anyhow!("read failed: {}", f.code))?;
    assert_eq!(bytes, payload);

    // Enforces max_bytes ceiling as 429 resource_exhausted for MCP callers.
    let Err(too_large) = crate::storage::read_direct_object_bytes_with_config(
        &config, &service, &call, &obj_ref, 4,
    )
    .await
    else {
        panic!("oversized object must be rejected");
    };
    assert_eq!(too_large.status, StatusCode::TOO_MANY_REQUESTS);
    assert_eq!(too_large.code, "resource_exhausted");

    // Rejects store aliases not bound to the calling service.
    let unbound = scenery_wire::ObjectRef {
        store: "other_store".into(),
        ..obj_ref
    };
    let Err(forbidden) = crate::storage::read_direct_object_bytes_with_config(
        &config, &service, &call, &unbound, 1024,
    )
    .await
    else {
        panic!("unbound store must be rejected");
    };
    assert_eq!(forbidden.status, StatusCode::FORBIDDEN);
    Ok(())
}

#[tokio::test]
async fn tenant_quotas_enforce_bytes_objects_overwrite_delta_and_deletes() -> Result<()> {
    let dir = tempfile::tempdir()?;
    let root = dir.path().canonicalize()?;
    let (config, mut store) = setup_local_store(&root)?;
    store["tenant_scoped"] = json!(true);
    store["max_tenant_bytes"] = json!(10);
    store["max_tenant_objects"] = json!(2);
    let tracker = crate::storage::QuotaTracker::default();
    let query = BTreeMap::new();

    let call_local = |method: Method, tenant: &'static str, key: &'static str, recursive: bool, body: &'static [u8]| {
        let config = config.clone();
        let store = store.clone();
        let tracker = tracker.clone();
        let query = query.clone();
        async move {
            let req = into_incoming(method, Bytes::from_static(body), &[])
                .await
                .unwrap();
            serve(
                req,
                Selection {
                    config: &config,
                    store: &store,
                    name: "files",
                    tenant,
                    key: Some(key),
                    recursive,
                    query: &query,
                    quota: crate::storage::resolve_quota(&store, None),
                    quota_tracker: Some(&tracker),
                    db: None,
                },
            )
            .await
        }
    };

    // Tenant A writes 6 bytes (1 object, 6 bytes) -> ok.
    assert_eq!(
        call_local(Method::PUT, "tenant-a", "a.bin", false, b"123456")
            .await
            .map_err(|f| anyhow::anyhow!("put a failed: {}", f.code))?
            .status(),
        StatusCode::CREATED
    );
    // Tenant A overwrites a.bin with 8 bytes -> delta is +2 bytes, 0 objects -> ok (8/10 bytes, 1/2 objects).
    assert_eq!(
        call_local(Method::PUT, "tenant-a", "a.bin", false, b"12345678")
            .await
            .map_err(|f| anyhow::anyhow!("overwrite a failed: {}", f.code))?
            .status(),
        StatusCode::CREATED
    );
    // Tenant A tries to overwrite a.bin with 11 bytes -> exceeds 10 byte quota.
    let err = call_local(Method::PUT, "tenant-a", "a.bin", false, b"12345678901")
        .await
        .unwrap_err();
    assert_eq!(err.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(err.code, "storage_quota_exceeded");
    assert_eq!(err.envelope()["meta"]["quota"], "bytes");

    // Tenant A adds second object b.bin (2 bytes -> 10/10 bytes, 2/2 objects) -> ok.
    assert_eq!(
        call_local(Method::PUT, "tenant-a", "b.bin", false, b"90")
            .await
            .map_err(|f| anyhow::anyhow!("put b failed: {}", f.code))?
            .status(),
        StatusCode::CREATED
    );
    // Tenant A tries to add 0-byte third object c.bin -> exceeds 2-object quota.
    let err = call_local(Method::PUT, "tenant-a", "c.bin", false, b"")
        .await
        .unwrap_err();
    assert_eq!(err.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(err.code, "storage_quota_exceeded");
    assert_eq!(err.envelope()["meta"]["quota"], "objects");

    // Tenant B is completely isolated from Tenant A's quota.
    assert_eq!(
        call_local(Method::PUT, "tenant-b", "x.bin", false, b"1234567890")
            .await
            .map_err(|f| anyhow::anyhow!("tenant b put failed: {}", f.code))?
            .status(),
        StatusCode::CREATED
    );

    // Deleting b.bin frees 2 bytes and 1 object slot for Tenant A.
    assert_eq!(
        call_local(Method::DELETE, "tenant-a", "b.bin", false, b"")
            .await
            .map_err(|f| anyhow::anyhow!("delete b failed: {}", f.code))?
            .status(),
        StatusCode::NO_CONTENT
    );
    assert_eq!(
        call_local(Method::PUT, "tenant-a", "tmp/c.bin", false, b"ab")
            .await
            .map_err(|f| anyhow::anyhow!("put tmp/c failed: {}", f.code))?
            .status(),
        StatusCode::CREATED
    );

    // Recursive delete frees matching objects so a fresh 10-byte write fits.
    assert_eq!(
        call_local(Method::DELETE, "tenant-a", "", true, b"")
            .await
            .map_err(|f| anyhow::anyhow!("recursive delete failed: {}", f.code))?
            .status(),
        StatusCode::NO_CONTENT
    );
    assert_eq!(
        call_local(Method::PUT, "tenant-a", "fresh.bin", false, b"0123456789")
            .await
            .map_err(|f| anyhow::anyhow!("fresh put failed: {}", f.code))?
            .status(),
        StatusCode::CREATED
    );

    // Cold-start scan on a fresh QuotaTracker observes existing disk usage accurately.
    let fresh_tracker = crate::storage::QuotaTracker::default();
    let req = into_incoming(Method::PUT, Bytes::from_static(b"x"), &[]).await?;
    let err = serve(
        req,
        Selection {
            config: &config,
            store: &store,
            name: "files",
            tenant: "tenant-a",
            key: Some("extra.bin"),
            recursive: false,
            query: &query,
            quota: crate::storage::resolve_quota(&store, None),
            quota_tracker: Some(&fresh_tracker),
            db: None,
        },
    )
    .await
    .unwrap_err();
    assert_eq!(err.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(err.code, "storage_quota_exceeded");
    Ok(())
}

#[tokio::test]
async fn commit_staged_moves_local_staging_file_zero_copy_and_enforces_quota() -> Result<()> {
    let dir = tempfile::tempdir()?;
    let root = dir.path().canonicalize()?;
    let (config, mut store) = setup_local_store(&root)?;
    store["tenant_scoped"] = json!(true);
    store["max_tenant_bytes"] = json!(16);
    store["max_tenant_objects"] = json!(2);
    let tracker = crate::storage::QuotaTracker::default();
    let query = BTreeMap::new();

    // Stage directly into the local store's staging directory.
    let staging_id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
    let (mut file, staged_path, store_root, gen_id, staging_name, lease) =
        open_staging_file(&store, &config["namespace"], staging_id).await?;
    // Verify reclaim_scan-compatible 32-hex filename (no prefix) and held maintenance.lock lease.
    assert_eq!(staging_name, staging_id);
    {
        let maint = File::options()
            .read(true)
            .write(true)
            .open(root.join("maintenance.lock"))?;
        assert_eq!(
            fs::flock(&maint, FlockOperation::NonBlockingLockExclusive),
            Err(Errno::AGAIN),
            "staging lease must hold shared maintenance.lock while staged file is active"
        );
    }
    let payload = b"staged-local-12";
    file.write_all(payload).await?;
    file.flush().await?;
    file.sync_all().await?;
    drop(file);
    let digest = hex(&Sha256::digest(payload));
    let staged_ref = scenery_wire::StagedObjectRef {
        staging_id: staging_id.into(),
        store: Some("files".into()),
        tenant_id: Some("tenant-a".into()),
        size: payload.len() as u64,
        sha256: digest.clone(),
        content_type: "application/octet-stream".into(),
        filename: Some("scene.glb".into()),
    };
    let backend = crate::storage::StagedBackend::LocalFile {
        path: staged_path.clone(),
        store_root: Some(store_root),
        generation_id: Some(gen_id),
        staging_name: Some(staging_name),
        lease: Some(std::sync::Arc::new(lease)),
    };
    let opts = crate::storage::CommitOptions {
        content_type: Some("model/gltf-binary".into()),
        metadata: Some(json!({"source": "upload"})),
        if_match: None,
        if_none_match: true,
    };
    let (reply, moved_in_place) = commit_staged(
        Selection {
            config: &config,
            store: &store,
            name: "files",
            tenant: "tenant-a",
            key: Some("models/scene.glb"),
            recursive: false,
            query: &query,
            quota: crate::storage::resolve_quota(&store, None),
            quota_tracker: Some(&tracker),
            db: None,
        },
        &staged_ref,
        &backend,
        &opts,
    )
    .await
    .map_err(|f| anyhow::anyhow!("commit failed: {}", f.code))?;
    assert!(moved_in_place, "expected zero-copy in-place rename");
    assert_eq!(reply.status(), StatusCode::CREATED);
    assert!(!staged_path.exists(), "staged file should have been moved");
    // Dropping backend releases the shared maintenance.lock lease.
    drop(backend);
    {
        let maint = File::options()
            .read(true)
            .write(true)
            .open(root.join("maintenance.lock"))?;
        assert!(
            fs::flock(&maint, FlockOperation::NonBlockingLockExclusive).is_ok(),
            "exclusive maintenance.lock must succeed once staging lease is dropped"
        );
    }
    let obj: Value = serde_json::from_slice(&reply.into_body().collect().await?.to_bytes())?;
    assert_eq!(obj["size_bytes"], payload.len());
    assert_eq!(obj["sha256"], digest);
    assert_eq!(obj["content_type"], "model/gltf-binary");
    assert_eq!(obj["metadata"]["source"], "upload");

    // A second staged commit of 5 bytes exceeds 16-byte quota (15 + 5 = 20) and leaves staged file intact.
    let staging_id2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
    let (mut file2, staged_path2, store_root2, gen_id2, staging_name2, lease2) =
        open_staging_file(&store, &config["namespace"], staging_id2).await?;
    file2.write_all(b"12345").await?;
    file2.flush().await?;
    file2.sync_all().await?;
    drop(file2);
    let staged_ref2 = scenery_wire::StagedObjectRef {
        staging_id: staging_id2.into(),
        store: Some("files".into()),
        tenant_id: Some("tenant-a".into()),
        size: 5,
        sha256: hex(&Sha256::digest(b"12345")),
        content_type: "application/octet-stream".into(),
        filename: None,
    };
    let backend2 = crate::storage::StagedBackend::LocalFile {
        path: staged_path2.clone(),
        store_root: Some(store_root2),
        generation_id: Some(gen_id2),
        staging_name: Some(staging_name2),
        lease: Some(std::sync::Arc::new(lease2)),
    };
    let err = commit_staged(
        Selection {
            config: &config,
            store: &store,
            name: "files",
            tenant: "tenant-a",
            key: Some("models/over.bin"),
            recursive: false,
            query: &query,
            quota: crate::storage::resolve_quota(&store, None),
            quota_tracker: Some(&tracker),
            db: None,
        },
        &staged_ref2,
        &backend2,
        &crate::storage::CommitOptions {
            content_type: None,
            metadata: None,
            if_match: None,
            if_none_match: false,
        },
    )
    .await
    .err()
    .expect("quota exceeded commit must fail");
    assert_eq!(err.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(err.code, "storage_quota_exceeded");
    assert!(staged_path2.exists(), "failed commit must not delete staged file");
    let _ = std::fs::remove_file(&staged_path2);
    Ok(())
}

#[tokio::test]
async fn local_quota_cross_process_consistency_detects_concurrent_process_mutations() -> Result<()> {
    let dir = tempfile::tempdir()?;
    let root = dir.path().canonicalize()?;
    let (config, mut store) = setup_local_store(&root)?;
    store["tenant_scoped"] = json!(true);
    store["max_tenant_bytes"] = json!(10);
    store["max_tenant_objects"] = json!(5);
    let query = BTreeMap::new();

    // Two independent QuotaTrackers simulate two Host processes sharing the same local store.
    let proc_a = crate::storage::QuotaTracker::default();
    let proc_b = crate::storage::QuotaTracker::default();

    // Process A writes 4 bytes (4/10).
    let req = into_incoming(Method::PUT, Bytes::from_static(b"1234"), &[]).await?;
    assert_eq!(
        serve(
            req,
            Selection {
                config: &config,
                store: &store,
                name: "files",
                tenant: "tenant-a",
                key: Some("a.bin"),
                recursive: false,
                query: &query,
                quota: crate::storage::resolve_quota(&store, None),
                quota_tracker: Some(&proc_a),
                db: None,
            },
        )
        .await
        .ok()
        .unwrap()
        .status(),
        StatusCode::CREATED
    );

    // Process B writes 4 bytes (8/10) and caches 8 bytes in its in-process tracker.
    let req = into_incoming(Method::PUT, Bytes::from_static(b"5678"), &[]).await?;
    assert_eq!(
        serve(
            req,
            Selection {
                config: &config,
                store: &store,
                name: "files",
                tenant: "tenant-a",
                key: Some("b.bin"),
                recursive: false,
                query: &query,
                quota: crate::storage::resolve_quota(&store, None),
                quota_tracker: Some(&proc_b),
                db: None,
            },
        )
        .await
        .ok()
        .unwrap()
        .status(),
        StatusCode::CREATED
    );

    // Process A still had 4 bytes cached, but mutation.lock sequence changed when
    // Process B wrote b.bin — Process A must rescan and reject a 3-byte write (8 + 3 = 11 > 10)!
    let req = into_incoming(Method::PUT, Bytes::from_static(b"901"), &[]).await?;
    let err = serve(
        req,
        Selection {
            config: &config,
            store: &store,
            name: "files",
            tenant: "tenant-a",
            key: Some("c.bin"),
            recursive: false,
            query: &query,
            quota: crate::storage::resolve_quota(&store, None),
            quota_tracker: Some(&proc_a),
            db: None,
        },
    )
    .await
    .err()
    .expect("Process A must detect Process B's write via mutation.lock seq");
    assert_eq!(err.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(err.code, "storage_quota_exceeded");

    // Process B deletes b.bin (now 4/10 on disk). Process A must observe the deletion
    // via mutation.lock seq and allow a 6-byte write (4 + 6 = 10/10)!
    let req = into_incoming(Method::DELETE, Bytes::new(), &[]).await?;
    assert_eq!(
        serve(
            req,
            Selection {
                config: &config,
                store: &store,
                name: "files",
                tenant: "tenant-a",
                key: Some("b.bin"),
                recursive: false,
                query: &query,
                quota: crate::storage::resolve_quota(&store, None),
                quota_tracker: Some(&proc_b),
                db: None,
            },
        )
        .await
        .ok()
        .unwrap()
        .status(),
        StatusCode::NO_CONTENT
    );

    let req = into_incoming(Method::PUT, Bytes::from_static(b"abcdef"), &[]).await?;
    assert_eq!(
        serve(
            req,
            Selection {
                config: &config,
                store: &store,
                name: "files",
                tenant: "tenant-a",
                key: Some("d.bin"),
                recursive: false,
                query: &query,
                quota: crate::storage::resolve_quota(&store, None),
                quota_tracker: Some(&proc_a),
                db: None,
            },
        )
        .await
        .ok()
        .unwrap()
        .status(),
        StatusCode::CREATED
    );
    Ok(())
}
