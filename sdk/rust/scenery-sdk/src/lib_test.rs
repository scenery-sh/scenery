use super::*;
use std::collections::BTreeMap;
use std::time::Duration;
use tokio::sync::{Notify, mpsc};

#[test]
fn standalone_context_keeps_cancellation_channel_open() {
    run(async {
        let mut ctx =
            Context::with_principal(Some("usr_1"), Some("tnt_1")).with_execution_id("exec_1");
        assert_eq!(ctx.invocation.principal.as_deref(), Some("usr_1"));
        assert_eq!(ctx.invocation.tenant_id.as_deref(), Some("tnt_1"));
        assert_eq!(ctx.invocation.execution_id.as_deref(), Some("exec_1"));
        let mut cloned = ctx.clone();
        assert!(
            tokio::time::timeout(Duration::from_millis(20), ctx.canceled())
                .await
                .is_err(),
            "standalone Context::canceled() must remain pending while live"
        );
        drop(ctx);
        assert!(
            tokio::time::timeout(Duration::from_millis(20), cloned.canceled())
                .await
                .is_err(),
            "cloned standalone Context::canceled() must remain pending"
        );
        Ok::<(), Error>(())
    })
    .unwrap();
}

#[test]
fn shutdown_drains_an_admitted_invocation_and_its_telemetry() {
    run(async { tokio::time::timeout(Duration::from_secs(3), prove_shutdown_drain()).await? })
        .unwrap();
}

async fn prove_shutdown_drain() -> Result<()> {
    let directory = std::env::temp_dir().join(format!("sw-{}", std::process::id()));
    std::fs::create_dir(&directory)?;
    struct RemoveTestDirectory(PathBuf);
    impl Drop for RemoveTestDirectory {
        fn drop(&mut self) {
            let _ = std::fs::remove_dir_all(&self.0);
        }
    }
    let _cleanup = RemoveTestDirectory(directory.clone());
    let worker_socket = directory.join("worker");
    let host_socket = directory.join("host");
    let collector = UnixListener::bind(&host_socket)?;
    let (received, mut batch) = mpsc::unbounded_channel();
    let receiver = tokio::spawn(async move {
        let (socket, _) = collector.accept().await.unwrap();
        let handler = service_fn(move |request: Request<Incoming>| {
            let received = received.clone();
            async move {
                assert_eq!(request.uri().path(), "/host/v1/telemetry");
                assert_eq!(request.headers()["x-worker-scope"], "test-scope");
                let body = request.into_body().collect().await?.to_bytes();
                received.send(body).unwrap();
                Ok::<_, hyper::Error>(json(br#"{"accepted":1}"#.to_vec()))
            }
        });
        let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
            .serve_connection(TokioIo::new(socket), handler)
            .await;
    });
    let stop = Arc::new(Notify::new());
    let stopping = Arc::clone(&stop);
    let entered = Arc::new(Notify::new());
    let worker_entered = Arc::clone(&entered);
    let release = Arc::new(Notify::new());
    let worker_release = Arc::clone(&release);
    let launch = Launch {
        worker_socket: worker_socket.clone(),
        host_socket,
        token: "test-token".into(),
        identity: Identity {
            abi: 1,
            service: "example/service/worker".into(),
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
        },
        parent_death_fd: None,
    };
    let worker = tokio::spawn(async move {
        serve_until(
            launch,
            move |_, context| {
                let entered = Arc::clone(&worker_entered);
                let release = Arc::clone(&worker_release);
                Box::pin(async move {
                    entered.notify_one();
                    release.notified().await;
                    context
                        .telemetry(&[TelemetryRecord {
                            kind: "log",
                            name: "drain",
                            message: "handler completed",
                            elapsed_ns: 0,
                            attributes: BTreeMap::new(),
                        }])
                        .await?;
                    Ok(Output::json(RawValue::from_string("{}".into())?))
                })
            },
            stopping.notified(),
        )
        .await
    });
    let socket = loop {
        if let Ok(socket) = UnixStream::connect(&worker_socket).await {
            break socket;
        }
        sleep(Duration::from_millis(1)).await;
    };
    let (mut client, connection) =
        hyper::client::conn::http2::handshake(TokioExecutor::new(), TokioIo::new(socket)).await?;
    let connection = tokio::spawn(connection);
    let request = Request::post("/worker/v1/invoke")
        .header(AUTHORIZATION, "Bearer test-token")
        .body(full(Bytes::from_static(
            br#"{"service":"example/service/worker","operation":"example/operation/test","mode":"direct","context":{"invocation_id":"test","scope":"test-scope","generation":1,"contract_revision":"contract"},"input":{}}"#,
        )))?;
    let response = tokio::spawn(async move { client.send_request(request).await });
    entered.notified().await;
    stop.notify_one();
    while UnixStream::connect(&worker_socket).await.is_ok() {
        sleep(Duration::from_millis(1)).await;
    }
    release.notify_one();
    let response = response.await??;
    assert_eq!(response.status(), StatusCode::OK);
    response.into_body().collect().await?;
    let batch: serde_json::Value =
        serde_json::from_slice(&batch.recv().await.ok_or("telemetry batch missing")?)?;
    assert_eq!(batch[0]["message"], "handler completed");
    worker.await??;
    receiver.abort();
    connection.abort();
    Ok(())
}

#[cfg(unix)]
#[test]
fn serve_stops_when_parent_death_pipe_closes() {
    use std::os::fd::IntoRawFd;

    run(async {
        tokio::time::timeout(Duration::from_secs(3), async {
            let directory = std::env::temp_dir().join(format!("sw-parent-{}", std::process::id()));
            let _ = std::fs::remove_dir_all(&directory);
            std::fs::create_dir(&directory)?;
            struct RemoveTestDirectory(PathBuf);
            impl Drop for RemoveTestDirectory {
                fn drop(&mut self) {
                    let _ = std::fs::remove_dir_all(&self.0);
                }
            }
            let _cleanup = RemoveTestDirectory(directory.clone());
            let worker_socket = directory.join("worker");
            let (reader, writer) = std::io::pipe()?;
            let launch = Launch {
                worker_socket: worker_socket.clone(),
                host_socket: directory.join("host"),
                token: "test-token".into(),
                identity: Identity {
                    abi: 1,
                    service: "example/service/worker".into(),
                    contract_revision: "contract".into(),
                    implementation_revision: "implementation".into(),
                },
                parent_death_fd: Some(reader.into_raw_fd()),
            };
            let task = tokio::spawn(async move {
                serve(launch, |_, _| {
                    Box::pin(async { Ok(Output::json(RawValue::from_string("{}".into())?)) })
                })
                .await
            });
            while UnixStream::connect(&worker_socket).await.is_err() {
                sleep(Duration::from_millis(1)).await;
            }
            drop(writer);
            task.await??;
            Ok::<(), Error>(())
        })
        .await?
    })
    .unwrap();
}

#[test]
fn event_emit_failure_attaches_delivery_and_normalizes_server_errors() {
    let forbidden = event_emit_failure(
        StatusCode::FORBIDDEN,
        br#"{"code":"permission_denied","message":"denied"}"#,
    );
    assert_eq!(forbidden.code.as_deref(), Some("permission_denied"));
    assert_eq!(
        forbidden.meta.as_ref().and_then(|m| m["delivery"].as_str()),
        Some("not_sent")
    );

    let internal = event_emit_failure(
        StatusCode::INTERNAL_SERVER_ERROR,
        br#"{"code":"system.internal","message":"contract implementation failure"}"#,
    );
    assert_eq!(internal.code.as_deref(), Some("unavailable"));
    assert_eq!(
        internal.meta.as_ref().and_then(|m| m["delivery"].as_str()),
        Some("unknown")
    );

    let check_not_sent = |payload: String| {
        let err = run(async move {
            let (_tx, canceled) = watch::channel(());
            let ctx = Context {
                invocation: InvocationContext {
                    invocation_id: "inv".into(),
                    scope: "scope".into(),
                    generation: 1,
                    contract_revision: "rev".into(),
                    principal: None,
                    tenant_id: None,
                    traceparent: None,
                    deadline: None,
                    locale: None,
                    execution_id: None,
                    metadata: None,
                    staged_object: None,
                },
                host: Host {
                    socket: Arc::new(PathBuf::from("/nonexistent")),
                    token: Arc::from("token"),
                    sender: Arc::new(Mutex::new(None)),
                },
                canceled,
                _keep_canceled_open: None,
            };
            ctx.emit_event("accepted", &payload).await.map(|_| ())
        })
        .unwrap_err();
        let failure = err
            .downcast_ref::<BindingFailure>()
            .expect("binding failure");
        assert_eq!(failure.code.as_deref(), Some("unavailable"));
        assert_eq!(
            failure.meta.as_ref().and_then(|m| m["delivery"].as_str()),
            Some("not_sent")
        );
    };
    check_not_sent("x".repeat(MAX_METADATA + 1));
    check_not_sent("small".into());
    let bad_reply = unavailable_failure(Delivery::Unknown, "invalid event receipt");
    assert_eq!(
        bad_reply.meta.as_ref().and_then(|m| m["delivery"].as_str()),
        Some("unknown")
    );
}

#[test]
fn runtime_parity_v1_transport_errors() {
    let raw = std::fs::read_to_string(
        std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../../internal/contract/testdata/runtime-parity-v1.json"),
    )
    .expect("read runtime-parity-v1.json");
    let doc: serde_json::Value = serde_json::from_str(&raw).expect("parse runtime-parity-v1.json");
    let cases = doc["transport_errors"]
        .as_array()
        .expect("transport_errors array");
    for case in cases {
        let name = case["name"].as_str().unwrap();
        let status = StatusCode::from_u16(case["status"].as_u64().unwrap() as u16).unwrap();
        let body = case["body"].as_str().unwrap().as_bytes();
        let want_code = case["want_code"].as_str().unwrap();
        let want_delivery = case["want_delivery"].as_str().unwrap();
        let failure = event_emit_failure(status, body);
        assert_eq!(
            failure.code.as_deref(),
            Some(want_code),
            "parity case {name}: code mismatch"
        );
        assert_eq!(
            failure.meta.as_ref().and_then(|m| m["delivery"].as_str()),
            Some(want_delivery),
            "parity case {name}: delivery mismatch"
        );
    }
}

#[test]
fn streamed_binary_invocation_decodes_field_and_top_level_and_rejects_mismatch() {
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    rt.block_on(async {
        let make_frame = |meta: &[u8], payload: &[u8]| {
            let mut buf = BytesMut::with_capacity(4 + meta.len() + payload.len());
            buf.put_u32(meta.len() as u32);
            buf.extend_from_slice(meta);
            buf.extend_from_slice(payload);
            Full::new(buf.freeze())
        };
        let payload = b"hello streamed rust binary world!";
        let meta = serde_json::to_vec(&serde_json::json!({
            "service": "lidar/service/lidar",
            "operation": "lidar/operation/upload",
            "mode": "direct",
            "context": {
                "invocation_id": "inv-1",
                "scope": "scope-1",
                "generation": 1,
                "contract_revision": "rev-1"
            },
            "input": {"filename": "scan.laz", "content": ""}
        }))
        .unwrap();

        // 1. Named field injection (`x-worker-stream-field: content`).
        let mut headers = hyper::HeaderMap::new();
        headers.insert(
            STREAM_SIZE_HEADER,
            payload.len().to_string().parse().unwrap(),
        );
        headers.insert(STREAM_FIELD_HEADER, "content".parse().unwrap());
        let inv = match read_streamed_invocation(&headers, make_frame(&meta, payload)).await {
            Ok(inv) => inv,
            Err(status) => panic!("decode named-field streamed invocation failed: {status}"),
        };
        let parsed: serde_json::Value = serde_json::from_str(inv.input.get()).unwrap();
        assert_eq!(parsed["filename"], "scan.laz");
        assert_eq!(
            parsed["content"].as_str().unwrap(),
            "aGVsbG8gc3RyZWFtZWQgcnVzdCBiaW5hcnkgd29ybGQh"
        );

        // 2. Top-level bytes input (empty stream field header).
        let mut top_headers = hyper::HeaderMap::new();
        top_headers.insert(STREAM_SIZE_HEADER, "3".parse().unwrap());
        let inv_top = match read_streamed_invocation(&top_headers, make_frame(&meta, b"abc")).await {
            Ok(inv) => inv,
            Err(status) => panic!("decode top-level streamed invocation failed: {status}"),
        };
        assert_eq!(inv_top.input.get(), "\"YWJj\"");

        // 3. Mismatched stream size fails closed with 400 Bad Request.
        let mut bad_headers = hyper::HeaderMap::new();
        bad_headers.insert(STREAM_SIZE_HEADER, "99".parse().unwrap());
        let err = read_streamed_invocation(&bad_headers, make_frame(&meta, b"short"))
            .await
            .err()
            .expect("expected 400 Bad Request on mismatched size");
        assert_eq!(err, StatusCode::BAD_REQUEST);
    });
}

#[test]
fn durable_workflow_step_sleep_wait_and_202_suspension_over_h2() {
    use std::sync::atomic::{AtomicUsize, Ordering};
    let rt = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
        .unwrap();
    rt.block_on(async {
        let dir = std::env::temp_dir().join(format!(
            "scenery-sdk-wf-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let host_socket = dir.join("host.sock");
        let worker_socket = dir.join("worker.sock");
        let token = "rust-sdk-workflow-test-token-at-least-32-chars";

        // Mock Host capability server storing step checkpoints & wait state.
        let steps: Arc<Mutex<std::collections::HashMap<String, serde_json::Value>>> =
            Arc::new(Mutex::new(std::collections::HashMap::new()));
        let sleep_ready = Arc::new(std::sync::atomic::AtomicBool::new(false));
        let event_mode = Arc::new(Mutex::new("suspended".to_string()));
        let host_steps = Arc::clone(&steps);
        let host_sleep_ready = Arc::clone(&sleep_ready);
        let host_event_mode = Arc::clone(&event_mode);
        let host_listener = UnixListener::bind(&host_socket).unwrap();
        let host_task = tokio::spawn(async move {
            while let Ok((socket, _)) = host_listener.accept().await {
                let steps = Arc::clone(&host_steps);
                let sleep_ready = Arc::clone(&host_sleep_ready);
                let event_mode = Arc::clone(&host_event_mode);
                tokio::spawn(async move {
                    let svc = service_fn(move |req: Request<Incoming>| {
                        let steps = Arc::clone(&steps);
                        let sleep_ready = Arc::clone(&sleep_ready);
                        let event_mode = Arc::clone(&event_mode);
                        async move {
                            let path = req.uri().path().to_owned();
                            let bytes = req.into_body().collect().await.unwrap().to_bytes();
                            let body: serde_json::Value =
                                serde_json::from_slice(&bytes).unwrap_or_default();
                            let reply = match path.as_str() {
                                "/host/v1/durable/step/load" => {
                                    let name = body["step_name"].as_str().unwrap_or("");
                                    let map = steps.lock().await;
                                    match map.get(name) {
                                        Some(v) => serde_json::json!({ "found": true, "output": v }),
                                        None => serde_json::json!({ "found": false }),
                                    }
                                }
                                "/host/v1/durable/step/save" => {
                                    let name = body["step_name"].as_str().unwrap_or("").to_owned();
                                    steps.lock().await.insert(name, body["output"].clone());
                                    serde_json::json!({ "ok": true })
                                }
                                "/host/v1/durable/wait" => match body["kind"].as_str() {
                                    Some("sleep") => {
                                        if sleep_ready.load(Ordering::SeqCst) {
                                            serde_json::json!({ "status": "resolved", "output": { "woke_at": "2026-12-08T00:00:00Z" } })
                                        } else {
                                            serde_json::json!({ "status": "suspended", "wake_at": "2026-12-08T00:00:00Z" })
                                        }
                                    }
                                    Some("event") => match event_mode.lock().await.as_str() {
                                        "resolved" => serde_json::json!({ "status": "resolved", "output": { "order_id": "ord-7", "paid": true } }),
                                        "timed_out" => serde_json::json!({ "status": "timed_out" }),
                                        _ => serde_json::json!({ "status": "suspended" }),
                                    },
                                    _ => serde_json::json!({ "status": "invalid" }),
                                },
                                "/host/v1/durable/signal" => serde_json::json!({ "woken": 1 }),
                                _ => serde_json::json!({}),
                            };
                            Ok::<_, Infallible>(json(serde_json::to_vec(&reply).unwrap()))
                        }
                    });
                    let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                        .serve_connection(TokioIo::new(socket), svc)
                        .await;
                });
            }
        });

        let identity = Identity {
            abi: scenery_wire::VERSION,
            service: "orders/service/orders".into(),
            contract_revision: "rev-wf".into(),
            implementation_revision: "impl-wf".into(),
        };
        let launch = Launch {
            worker_socket: worker_socket.clone(),
            host_socket: host_socket.clone(),
            token: token.into(),
            identity: identity.clone(),
            parent_death_fd: None,
        };
        let reserve_runs = Arc::new(AtomicUsize::new(0));
        let worker_runs = Arc::clone(&reserve_runs);
        let (stop_tx, mut stop_rx) = watch::channel(false);
        let worker_task = tokio::spawn(async move {
            let _ = serve_until(
                launch,
                move |_inv, ctx| {
                    let runs = Arc::clone(&worker_runs);
                    Box::pin(async move {
                        let _res: String = ctx
                            .step("reserve", || async {
                                runs.fetch_add(1, Ordering::SeqCst);
                                Ok("res-7".to_string())
                            })
                            .await?;
                        ctx.sleep("cooldown", std::time::Duration::from_secs(60))
                            .await?;
                        let ev: serde_json::Value = match ctx
                            .wait_for_event(
                                "wait-payment",
                                "payments.settled",
                                WaitForEventOptions {
                                    match_field: Some("order_id".into()),
                                    match_value: Some("ord-7".into()),
                                    timeout: Some(std::time::Duration::from_secs(300)),
                                },
                            )
                            .await
                        {
                            Ok(v) => v,
                            Err(err) if err.downcast_ref::<WaitTimeout>().is_some() => {
                                serde_json::json!({ "compensated": true })
                            }
                            Err(err) => return Err(err),
                        };
                        let woken = ctx
                            .signal_event("audit.done", Some("ord-7"), &serde_json::json!({"ok": true}))
                            .await?;
                        let out = encode_outcome(
                            &serde_json::json!({ "ev": ev, "woken": woken }),
                            "result",
                            "ok",
                        )?;
                        Ok(Output::json(out))
                    })
                },
                async move {
                    let _ = stop_rx.wait_for(|&done| done).await;
                },
            )
            .await;
        });

        // Wait for worker socket.
        for _ in 0..50 {
            if worker_socket.exists() {
                break;
            }
            tokio::time::sleep(std::time::Duration::from_millis(10)).await;
        }

        let invoke_once = || {
            let worker_socket = worker_socket.clone();
            let identity = identity.clone();
            async move {
                let stream = UnixStream::connect(&worker_socket).await.unwrap();
                let (mut sender, conn) = hyper::client::conn::http2::handshake(
                    TokioExecutor::new(),
                    TokioIo::new(stream),
                )
                .await
                .unwrap();
                tokio::spawn(conn);
                let inv = Invocation {
                    service: identity.service,
                    operation: "orders/operation/checkout".into(),
                    binding: None,
                    mode: "durable".into(),
                    context: InvocationContext {
                        invocation_id: "inv-1".into(),
                        scope: "scope-1".into(),
                        generation: 1,
                        contract_revision: identity.contract_revision,
                        principal: None,
                        tenant_id: None,
                        traceparent: None,
                        deadline: None,
                        locale: None,
                        execution_id: Some("exec-rust-1".into()),
                        metadata: None,
                        staged_object: None,
                    },
                    input: RawValue::from_string("{}".into()).unwrap(),
                };
                let req = Request::builder()
                    .method(Method::POST)
                    .uri(format!("http://worker{INVOKE_PATH}"))
                    .header(AUTHORIZATION, format!("Bearer {token}"))
                    .header(CONTENT_TYPE, "application/json")
                    .body(full(serde_json::to_vec(&inv).unwrap()))
                    .unwrap();
                let resp = sender.send_request(req).await.unwrap();
                let status = resp.status();
                let body = resp.into_body().collect().await.unwrap().to_bytes();
                (status, body)
            }
        };

        // Pass 1: reserve executes once, sleep suspends with HTTP 202.
        let (status, body) = invoke_once().await;
        assert_eq!(status, StatusCode::ACCEPTED);
        assert_eq!(&body[..], br#"{"suspended":true}"#);
        assert_eq!(reserve_runs.load(Ordering::SeqCst), 1);

        // Pass 2: sleep resolved, wait_for_event suspends with HTTP 202; reserve NOT re-run.
        sleep_ready.store(true, Ordering::SeqCst);
        let (status, _) = invoke_once().await;
        assert_eq!(status, StatusCode::ACCEPTED);
        assert_eq!(reserve_runs.load(Ordering::SeqCst), 1);

        // Pass 3: timeout branch runs compensation and completes with 200 OK.
        *event_mode.lock().await = "timed_out".into();
        let (status, body) = invoke_once().await;
        assert_eq!(status, StatusCode::OK);
        let doc: serde_json::Value = serde_json::from_slice(&body).unwrap();
        assert_eq!(doc["outcome"]["value"]["ev"]["compensated"], true);
        assert_eq!(doc["outcome"]["value"]["woken"], 1);
        assert_eq!(reserve_runs.load(Ordering::SeqCst), 1);

        // Pass 4: resolved event decodes payload cleanly.
        *event_mode.lock().await = "resolved".into();
        let (status, body) = invoke_once().await;
        assert_eq!(status, StatusCode::OK);
        let doc: serde_json::Value = serde_json::from_slice(&body).unwrap();
        assert_eq!(doc["outcome"]["value"]["ev"]["order_id"], "ord-7");
        assert_eq!(doc["outcome"]["value"]["ev"]["paid"], true);

        let _ = stop_tx.send(true);
        let _ = worker_task.await;
        host_task.abort();
        let _ = std::fs::remove_dir_all(&dir);
    });
}

#[test]
fn startup_config_parses_native_sql_databases_map() {
    let raw = r#"{"config":null,"databases":{"orders":"postgres://app:pw@127.0.0.1:5432/db?search_path=orders,scenery"}}"#;
    let parsed: StartupConfig = serde_json::from_str(raw).expect("parse StartupConfig");
    assert_eq!(
        parsed.databases.get("orders").map(String::as_str),
        Some("postgres://app:pw@127.0.0.1:5432/db?search_path=orders,scenery")
    );
}
