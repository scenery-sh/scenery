use super::*;

#[test]
fn bindings_answer_admission_failures_with_their_declared_outcomes() {
    let policy: Policy = serde_json::from_value(json!({
        "BindingAddress":"api", "AuthorizationStrategy":"deny_unless_allowed",
        "AuthorizationRules":[], "TotalInvocationTimeoutNanos":0, "MaxRequestHeaderBytes":0,
        "CORS":"none", "AllowedOrigins":[],
        "TransportStatuses":{"admission.unauthenticated":499, "admission.forbidden":404},
    }))
    .unwrap();
    let unauthenticated =
        || Fault::new(401, "unauthenticated", "invalid or missing authentication");
    for (fault, status, code) in [
        (unauthenticated(), 499, "admission.unauthenticated"),
        (Fault::forbidden(), 404, "admission.forbidden"),
        (Fault::invalid(), 400, "transport.invalid_request"),
    ] {
        let message = fault.message;
        let (answered, problem) = fault.problem(Some(&policy));
        assert_eq!(answered, status);
        // Generated clients select the failure branch by this code.
        assert_eq!(problem, json!({"code": code, "message": message}));
    }
    // Without a mapping the outcome keeps the status of the fault.
    let plain = Policy {
        transport_statuses: Default::default(),
        ..policy
    };
    let (status, problem) = unauthenticated().problem(Some(&plain));
    assert_eq!(status, 401);
    assert_eq!(problem["code"], "admission.unauthenticated");
    // Host capabilities are no binding and keep the internal code.
    let (status, problem) = Fault::forbidden().problem(None);
    assert_eq!(status, 403);
    assert_eq!(problem["code"], "permission_denied");
}

#[test]
fn control_calls_forward_only_a_real_invocation_credential() {
    let forwarded = |invocation: Option<&'static str>| {
        let mut headers = HeaderMap::new();
        headers.insert("authorization", HeaderValue::from_static("Bearer control"));
        if let Some(value) = invocation {
            headers.insert(
                "x-app-invocation-authorization",
                HeaderValue::from_static(value),
            );
        }
        forward_invocation_authorization(&mut headers);
        assert!(!headers.contains_key("x-app-invocation-authorization"));
        headers.get("authorization").cloned()
    };
    assert_eq!(forwarded(Some("Bearer user")).unwrap(), "Bearer user");
    // `scenery call` without `--as` used to send the header empty,
    // which turned every internal binding call into a 401.
    assert_eq!(forwarded(Some("")), None);
    assert_eq!(forwarded(Some("  ")), None);
    assert_eq!(forwarded(None), None);
}

#[tokio::test]
async fn production_worker_metadata_respects_declared_log_filters_and_api_cron() {
    let sink = telemetry::Sink::new(
        "inbox",
        false,
        &crate::plan::Observability {
            logs: crate::plan::EndpointFilter {
                include_endpoints: vec![],
                exclude_endpoints: vec!["orders.Mute".into()],
            },
            tracing: Default::default(),
        },
        Default::default(),
        &crate::plan::ReportIdentity {
            schema_revision: "sha256:fixture".into(),
            producer_version: "v1.0.0".into(),
        },
    )
    .unwrap();
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: String::new(),
            implementation_revision: String::new(),
            build_input_digest: String::new(),
            go_target: String::new(),
        },
        workers: Default::default(),
        retired: CancellationToken::new(),
    });
    let mut call = Call::new(
        generation,
        &HeaderMap::new(),
        "POST",
        "/orders",
        Duration::from_secs(5),
    )
    .unwrap();
    call.principal = Some(Claims {
        user: "user-1".into(),
        tenant: "tenant-1".into(),
        ..Claims::default()
    });
    call.cron_idempotency_key = Some("cron-key-1".into());
    let service = Service {
        address: "app/service/orders".into(),
        module: "orders".into(),
        name: "orders".into(),
        process: "orders".into(),
        runtime: "go".into(),
        operations: Default::default(),
        publishers: Default::default(),
        clients: Default::default(),
        bindings: vec![],
        durable: Default::default(),
        schedules: vec![],
        stores: Default::default(),
        egress: None,
    };
    let enabled = worker_invocation_metadata(&sink, &call, &service, "app/binding/create", "sync");
    assert_eq!(enabled["logs_enabled"], true);
    assert_eq!(
        enabled["api"],
        json!({"exposed": false, "auth_required": true})
    );
    assert_eq!(enabled["cron_idempotency_key"], "cron-key-1");
    let muted = worker_invocation_metadata(&sink, &call, &service, "app/binding/mute", "sync");
    assert_eq!(muted["logs_enabled"], false);
}

#[tokio::test]
async fn mcp_call_binding_over_durable_execution_attempts_durable_dispatch() {
    let (_sender, receiver) = watch::channel(None);
    let policy = json!({
        "BindingAddress":"orders/binding/mcp_sync", "AuthorizationStrategy":"public",
        "AuthorizationRules":[], "TotalInvocationTimeoutNanos":0, "MaxRequestHeaderBytes":0,
        "CORS":"none", "AllowedOrigins":[], "TransportStatuses":{},
    });
    let service: Service = serde_json::from_value(json!({
        "Address": "orders/service/orders", "Module": "orders", "Name": "orders",
        "Process": "worker-orders", "Runtime": "go",
        "Operations": {"orders/operation/sync": {"Input": "json", "Outcomes": {"result.ok": "json"}}},
        "Clients": {},
        "Bindings": [{
            "Address": "orders/binding/mcp_sync", "Operation": "orders/operation/sync",
            "Visibility": "", "Delivery": "call", "Execution": "orders/execution/sync",
            "HTTP": null, "MCP": true, "Policy": policy,
        }],
        "Durable": {
            "orders/execution/sync": {
                "Operation": "orders/operation/sync",
                "Registration": {
                    "Address": "orders/execution/sync", "EngineAddress": "orders/engine/main",
                    "ExternalName": "sync", "Service": "orders", "Revision": 1,
                    "DefaultTimeout": 5_000_000_000_u64, "DefaultLease": 5_000_000_000_u64,
                    "MaxAttempts": 1, "RetryInitial": 1000, "RetryMax": 1000,
                    "RetryBackoff": 1.0, "RetryJitter": 0.0, "SuccessRetention": 0, "FailureRetention": 0,
                    "MaxConcurrency": 1, "DeduplicationRetention": 0, "DeduplicationConflict": "return_existing"
                },
                "Dedupe": [], "Concurrency": []
            }
        },
        "Schedules": [], "Stores": {},
    }))
    .unwrap();
    let bundle: Bundle = serde_json::from_value(json!({
        "version": 1, "contract_revision": "contract", "programs": [],
        "reports": {"schema_revision": "sha256:fixture", "producer_version": "test"},
        "host": {"Name": "test", "Workers": []}, "types": {},
        "host_config_keys": [],
    }))
    .unwrap();
    let host = Host::new(
        bundle,
        Value::Null,
        Default::default(),
        "control".into(),
        crate::host::Mode::Production,
        (
            CancellationToken::new(),
            crate::assistant::Gateway::new(None, None, &[]).unwrap(),
        ),
        receiver,
    )
    .unwrap();
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "impl".into(),
            build_input_digest: "digest".into(),
            go_target: "worker".into(),
        },
        workers: Default::default(),
        retired: CancellationToken::new(),
    });
    let call = Call::new(
        generation,
        &HeaderMap::new(),
        "MCP",
        "/",
        Duration::from_secs(5),
    )
    .unwrap();
    let err = host
        .dispatch(&call, &service, &service.bindings[0], json!({}))
        .await
        .err()
        .expect("durable dispatch must run before direct worker lookup");
    // Without durable dispatch it would fail with unavailable (missing worker process);
    // taking the durable path attempts enqueue and returns dispatch.rejected when DB is absent.
    assert_eq!(err.code, "dispatch.rejected");
}

#[test]
fn operator_authorization_and_snake_case_principal_expressions() {
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: String::new(),
            implementation_revision: String::new(),
            build_input_digest: String::new(),
            go_target: String::new(),
        },
        workers: Default::default(),
        retired: CancellationToken::new(),
    });
    let operator_policy: Policy = serde_json::from_value(json!({
        "BindingAddress":"console/binding/list", "AuthorizationStrategy":"operator",
        "AuthorizationRules":[], "TotalInvocationTimeoutNanos":0, "MaxRequestHeaderBytes":0,
        "CORS":"none", "AllowedOrigins":[], "TransportStatuses":{},
    }))
    .unwrap();
    let rule_policy: Policy = serde_json::from_value(json!({
        "BindingAddress":"console/binding/custom", "AuthorizationStrategy":"deny_unless_allowed",
        "AuthorizationRules":[{"Name":"op", "Effect":"allow", "Expression":"principal.superadmin && principal.operator_mode && principal.tenant_id == \"t1\" && principal.impersonating"}],
        "TotalInvocationTimeoutNanos":0, "MaxRequestHeaderBytes":0,
        "CORS":"none", "AllowedOrigins":[], "TransportStatuses":{},
    }))
    .unwrap();

    let mut call = Call::new(
        generation.clone(),
        &HeaderMap::new(),
        "GET",
        "/console/requests",
        Duration::from_secs(5),
    )
    .unwrap();
    // Unauthenticated call is denied.
    assert!(Host::authorize(&call, &operator_policy, &json!({})).is_err());

    // Superadmin without active operator mode is denied.
    call.principal = Some(Claims {
        user: "u1".into(),
        tenant: "t1".into(),
        session: "s1".into(),
        superadmin: true,
        operator_mode: false,
        ..Claims::default()
    });
    assert!(Host::authorize(&call, &operator_policy, &json!({})).is_err());

    // Superadmin with active operator mode (even while impersonating) is admitted.
    call.principal = Some(Claims {
        user: "target".into(),
        tenant: "t1".into(),
        session: "s2".into(),
        actor: "u1".into(),
        impersonation_id: "imp1".into(),
        superadmin: true,
        operator_mode: true,
        ..Claims::default()
    });
    assert!(Host::authorize(&call, &operator_policy, &json!({})).is_ok());
    assert!(Host::authorize(&call, &rule_policy, &json!({})).is_ok());

    // Workload identity is never an operator.
    let mut workload_call = Call::new(
        generation,
        &HeaderMap::new(),
        "SCHEDULE",
        "/",
        Duration::from_secs(5),
    )
    .unwrap();
    workload_call.workload = Some(json!({"tenant_id": "t1"}));
    assert!(Host::authorize(&workload_call, &operator_policy, &json!({})).is_err());
    assert!(Host::authorize(&workload_call, &rule_policy, &json!({})).is_err());
}

#[test]
fn org_owner_authorization_and_org_role_expression_require_live_owner_role() {
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: Default::default(),
        retired: CancellationToken::new(),
    });
    let owner_policy: Policy = serde_json::from_value(json!({
        "BindingAddress": "teams/binding/create",
        "AuthorizationStrategy": "org_owner",
        "AuthorizationRules": [],
        "TotalInvocationTimeoutNanos": 0,
        "MaxRequestHeaderBytes": 0,
        "CORS": "none",
        "AllowedOrigins": [],
        "TransportStatuses": {},
    }))
    .unwrap();
    let rule_policy: Policy = serde_json::from_value(json!({
        "BindingAddress": "teams/binding/custom_owner",
        "AuthorizationStrategy": "deny_unless_allowed",
        "AuthorizationRules": [
            {"Effect": "allow", "Expression": "principal.org_role == \"owner\""}
        ],
        "TotalInvocationTimeoutNanos": 0,
        "MaxRequestHeaderBytes": 0,
        "CORS": "none",
        "AllowedOrigins": [],
        "TransportStatuses": {},
    }))
    .unwrap();

    let mut call = Call::new(
        generation.clone(),
        &HeaderMap::new(),
        "POST",
        "/teams",
        Duration::from_secs(5),
    )
    .unwrap();
    assert!(Host::authorize(&call, &owner_policy, &json!({})).is_err());
    assert!(Host::authorize(&call, &rule_policy, &json!({})).is_err());

    call.principal = Some(Claims {
        user: "u1".into(),
        tenant: "t1".into(),
        session: "s1".into(),
        org_role: "member".into(),
        ..Claims::default()
    });
    assert!(Host::authorize(&call, &owner_policy, &json!({})).is_err());
    assert!(Host::authorize(&call, &rule_policy, &json!({})).is_err());

    call.principal = Some(Claims {
        user: "u1".into(),
        tenant: "t1".into(),
        session: "s1".into(),
        org_role: "owner".into(),
        ..Claims::default()
    });
    assert!(Host::authorize(&call, &owner_policy, &json!({})).is_ok());
    assert!(Host::authorize(&call, &rule_policy, &json!({})).is_ok());

    let mut workload_call = Call::new(
        generation,
        &HeaderMap::new(),
        "SCHEDULE",
        "/",
        Duration::from_secs(5),
    )
    .unwrap();
    workload_call.workload = Some(json!({"tenant_id": "t1"}));
    assert!(Host::authorize(&workload_call, &owner_policy, &json!({})).is_err());
    assert!(Host::authorize(&workload_call, &rule_policy, &json!({})).is_err());
}

#[test]
fn operator_same_origin_check_rejects_foreign_origins_and_allows_matching() {
    let (_sender, receiver) = tokio::sync::watch::channel(None);
    let host = Host::new(
        crate::plan::Bundle {
            version: 1,
            contract_revision: "c".into(),
            host: crate::plan::HostPlan {
                name: "app".into(),
                workers: vec![],
                events: vec![],
                observability: Default::default(),
                security_headers: Default::default(),
                database_max_connections: 0,
                storage_quotas: Default::default(),
            authz_checks: Default::default(),
                mcp_servers: Default::default(),
                assistants: vec![],
            },
            types: Default::default(),
            programs: vec![],
            frontend: None,
            assets: vec![],
            auth: None,
            host_config_keys: vec![],
            reports: crate::plan::ReportIdentity {
                schema_revision: "sha256:test".into(),
                producer_version: "v1.0.0".into(),
            },
        },
        Value::Null,
        Default::default(),
        "control".into(),
        crate::host::Mode::Production,
        (
            CancellationToken::new(),
            crate::assistant::Gateway::new(None, None, &[]).unwrap(),
        ),
        receiver,
    )
    .unwrap();

    let mut same = HeaderMap::new();
    same.insert("origin", HeaderValue::from_static("https://app.example.test"));
    assert!(host.require_same_origin(&same, "app.example.test").is_ok());

    let mut insecure = HeaderMap::new();
    insecure.insert("origin", HeaderValue::from_static("http://app.example.test"));
    assert_eq!(
        host.require_same_origin(&insecure, "app.example.test")
            .unwrap_err()
            .status,
        403
    );

    let mut foreign = HeaderMap::new();
    foreign.insert("origin", HeaderValue::from_static("https://evil.example.test"));
    let err = host
        .require_same_origin(&foreign, "app.example.test")
        .unwrap_err();
    assert_eq!(err.status, 403);

    // No Origin header (e.g. non-browser CLI/server call) is allowed.
    assert!(
        host.require_same_origin(&HeaderMap::new(), "app.example.test")
            .is_ok()
    );
}

#[test]
fn api_key_principal_scopes_and_rate_limit_fault_work_as_declared() {
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: String::new(),
            implementation_revision: String::new(),
            build_input_digest: String::new(),
            go_target: String::new(),
        },
        workers: std::collections::BTreeMap::new(),
        retired: CancellationToken::new(),
    });
    let scoped_policy: Policy = serde_json::from_value(json!({
        "BindingAddress": "api",
        "AuthorizationStrategy": "deny_unless_allowed",
        "AuthorizationRules": [{
            "Effect": "allow",
            "Expression": "principal.auth_method == \"session\" || contains(principal.scopes, \"maps:read\")"
        }],
        "TotalInvocationTimeoutNanos": 0,
        "MaxRequestHeaderBytes": 0,
        "CORS": "none",
        "AllowedOrigins": [],
        "TransportStatuses": {},
    }))
    .unwrap();

    let mut call = Call::new(
        generation,
        &HeaderMap::new(),
        "GET",
        "/v1/maps",
        Duration::from_secs(5),
    )
    .unwrap();
    call.principal = Some(Claims {
        user: "u1".into(),
        tenant: "t1".into(),
        auth_method: "api_key".into(),
        api_key_id: "key-1".into(),
        api_key_profile: "service".into(),
        scopes: vec!["maps:read".into()],
        ..Claims::default()
    });
    assert!(Host::authorize(&call, &scoped_policy, &json!({})).is_ok());
    assert_eq!(call.principal_value()["auth_method"], "api_key");
    assert_eq!(call.principal_value()["api_key_id"], "key-1");
    assert_eq!(call.principal_value()["api_key_profile"], "service");

    let profile_policy: Policy = serde_json::from_value(json!({
        "BindingAddress": "api",
        "AuthorizationStrategy": "deny_unless_allowed",
        "AuthorizationRules": [{
            "Effect": "allow",
            "Expression": "principal.api_key_profile == \"service\""
        }],
        "TotalInvocationTimeoutNanos": 0,
        "MaxRequestHeaderBytes": 0,
        "CORS": "none",
        "AllowedOrigins": [],
        "TransportStatuses": {},
    }))
    .unwrap();
    assert!(Host::authorize(&call, &profile_policy, &json!({})).is_ok());
    call.principal.as_mut().unwrap().api_key_profile = "public".into();
    assert!(Host::authorize(&call, &profile_policy, &json!({})).is_err());

    // Key without required scope is forbidden.
    call.principal.as_mut().unwrap().scopes = vec!["projects:read".into()];
    assert!(Host::authorize(&call, &scoped_policy, &json!({})).is_err());

    // Empty/unknown auth_method (e.g. legacy durable memo) is NEVER silently promoted to "session".
    call.principal = Some(Claims {
        user: "u1".into(),
        tenant: "t1".into(),
        auth_method: "unknown".into(),
        ..Claims::default()
    });
    assert_eq!(call.principal_value()["auth_method"], "unknown");
    assert!(Host::authorize(&call, &scoped_policy, &json!({})).is_err());

    // Rate limit fault maps to 429 + admission.rate_limited + Retry-After.
    let fault = Fault::rate_limited(17);
    let (status, problem) = fault.problem(Some(&scoped_policy));
    assert_eq!(status, 429);
    assert_eq!(problem["code"], "admission.rate_limited");
    assert_eq!(fault.retry_after, Some(17));
}

#[tokio::test]
async fn cold_and_coalesced_worker_startup_emit_worker_start_spans() {
    use sha2::{Digest, Sha256};
    use std::collections::BTreeMap;
    use std::os::unix::fs::PermissionsExt;

    let directory = tempfile::Builder::new()
        .prefix("cold-span-")
        .tempdir_in("/tmp")
        .unwrap();
    let slow_fail = directory.path().join("slow-fail-worker");
    let script = b"#!/bin/sh\nsleep 0.08\nexit 1\n";
    std::fs::write(&slow_fail, script).unwrap();
    std::fs::set_permissions(&slow_fail, std::fs::Permissions::from_mode(0o700)).unwrap();
    let digest = format!("sha256:{}", crate::process::hex(&Sha256::digest(script)));

    let service: Service = serde_json::from_value(json!({
        "Address": "projects/service/projects",
        "Module": "projects",
        "Name": "projects",
        "Process": "projects",
        "Runtime": "go",
        "Operations": {
            "projects/operation/list": {"Input": "json", "Outcomes": {"result.ok": "json"}}
        },
        "Clients": {},
        "Bindings": [{
            "Address": "projects/binding/list_http",
            "Operation": "projects/operation/list",
            "Visibility": "",
            "Delivery": "call",
            "Execution": "projects/execution/list",
            "HTTP": null,
            "MCP": false,
            "Policy": {
                "BindingAddress": "projects/binding/list_http",
                "AuthorizationStrategy": "public",
                "AuthorizationRules": [],
                "TotalInvocationTimeoutNanos": 0,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {},
            },
        }],
        "Durable": {},
        "Schedules": [],
        "Stores": {},
    }))
    .unwrap();
    let program = crate::process::Program {
        process: "projects".into(),
        service: "projects/service/projects".into(),
        runtime: "go".into(),
        binary: slow_fail,
        digest,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "impl".into(),
            build_input_digest: "digest".into(),
            go_target: "worker".into(),
        },
        environment: Vec::new(),
        startup: None,
        artifact: None,
    };
    let slot = Arc::new(WorkerSlot::cold(directory.path().to_path_buf(), program));
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "impl".into(),
            build_input_digest: "digest".into(),
            go_target: "worker".into(),
        },
        workers: BTreeMap::from([("projects".to_owned(), slot)]),
        retired: CancellationToken::new(),
    });
    let (_sender, receiver) = watch::channel(Some(generation.clone()));
    let bundle: Bundle = serde_json::from_value(json!({
        "version": 1, "contract_revision": "contract", "programs": [],
        "reports": {"schema_revision": "sha256:fixture", "producer_version": "test"},
        "host": {"Name": "test", "Workers": []}, "types": {},
        "host_config_keys": [],
    }))
    .unwrap();
    let host = Host::new(
        bundle,
        Value::Null,
        Default::default(),
        "control".into(),
        crate::host::Mode::Test,
        (
            CancellationToken::new(),
            crate::assistant::Gateway::new(None, None, &[]).unwrap(),
        ),
        receiver,
    )
    .unwrap();

    // First call triggers the cold start; second call coalesces onto `Starting`.
    let req1 = Call::new(
        generation.clone(),
        &HeaderMap::new(),
        "GET",
        "/projects",
        Duration::from_secs(5),
    )
    .unwrap();
    let req2 = Call::new(
        generation.clone(),
        &HeaderMap::new(),
        "GET",
        "/projects",
        Duration::from_secs(5),
    )
    .unwrap();
    let (res1, res2) = tokio::join!(
        host.dispatch(&req1, &service, &service.bindings[0], json!({})),
        async {
            tokio::time::sleep(Duration::from_millis(15)).await;
            host.dispatch(&req2, &service, &service.bindings[0], json!({}))
                .await
        }
    );
    assert_eq!(res1.err().expect("cold start error").code, "unavailable");
    assert_eq!(res2.err().expect("coalesced start error").code, "unavailable");

    for (req, expected_state) in [(&req1, "cold"), (&req2, "starting")] {
        let snapshot = host.telemetry.snapshot(Some(&req.trace_id));
        let spans = snapshot["spans"].as_array().unwrap();
        assert_eq!(spans.len(), 1, "expected WORKER_START span for {expected_state}");
        let span = &spans[0];
        assert_eq!(span["type"], "WORKER_START");
        assert_eq!(span["endpoint_name"], "worker.start");
        assert_eq!(span["service_name"], "projects");
        assert_eq!(span["parent_span_id"], req.span_id);
        assert_ne!(span["span_id"], req.span_id);
        assert_eq!(span["is_root"], false);
        assert_eq!(span["is_error"], true);
        assert_eq!(span["error_code"], "unavailable");
        assert_eq!(
            span["events"][0]["data"]["worker_start"]["state"],
            expected_state
        );
    }

    // Root invocation (e.g. schedule with empty stack) attaches WORKER_START
    // under the root span and still emits the failed root span.
    let sched = Call::new(
        generation,
        &HeaderMap::new(),
        "SCHEDULE",
        "projects/schedule/sync",
        Duration::from_secs(5),
    )
    .unwrap();
    let err = host
        .invoke(
            &sched,
            &service,
            "projects/operation/list",
            None,
            "direct",
            &json!({}),
        )
        .await
        .err()
        .expect("schedule cold start error");
    assert_eq!(err.code, "unavailable");
    let snapshot = host.telemetry.snapshot(Some(&sched.trace_id));
    let spans = snapshot["spans"].as_array().unwrap();
    assert_eq!(spans.len(), 2);
    let start_span = spans
        .iter()
        .find(|span| span["type"] == "WORKER_START")
        .expect("WORKER_START span");
    let root_span = spans
        .iter()
        .find(|span| span["type"] == "SCHEDULE")
        .expect("SCHEDULE root span");
    assert_eq!(start_span["parent_span_id"], sched.span_id);
    assert_eq!(root_span["span_id"], sched.span_id);
    assert_eq!(root_span["is_error"], true);

    // Warm workers bypass startup and emit no WORKER_START span.
    let warm_worker = Arc::new(crate::process::Worker::test_worker(directory.path()).unwrap());
    let warm_gen = Arc::new(Generation {
        number: 2,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "impl".into(),
            build_input_digest: "digest".into(),
            go_target: "worker".into(),
        },
        workers: BTreeMap::from([(
            "projects".to_owned(),
            Arc::new(WorkerSlot::warm(
                directory.path().to_path_buf(),
                warm_worker.clone(),
            )),
        )]),
        retired: CancellationToken::new(),
    });
    let warm_req = Call::new(
        warm_gen,
        &HeaderMap::new(),
        "GET",
        "/projects",
        Duration::from_secs(5),
    )
    .unwrap();
    let _ = host
        .dispatch(&warm_req, &service, &service.bindings[0], json!({}))
        .await;
    warm_worker.stop_process();
    let warm_snapshot = host.telemetry.snapshot(Some(&warm_req.trace_id));
    let warm_spans = warm_snapshot["spans"].as_array().unwrap();
    assert!(
        warm_spans.iter().all(|span| span["type"] != "WORKER_START"),
        "warm worker must not emit WORKER_START: {warm_spans:?}"
    );
    assert!(
        warm_spans.iter().any(|span| span["type"] == "WORKER"),
        "warm worker must proceed directly to WORKER span: {warm_spans:?}"
    );
}

#[tokio::test]
async fn authz_check_e2e_caches_separates_sessions_and_invalidates_on_event() {
    use http_body_util::BodyExt;
    use hyper::service::service_fn;
    use hyper_util::rt::{TokioExecutor, TokioIo};
    use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};

    let directory = tempfile::tempdir().unwrap();
    let worker_socket = directory.path().join("worker.sock");
    let listener = tokio::net::UnixListener::bind(&worker_socket).unwrap();

    let check_calls = Arc::new(AtomicUsize::new(0));
    let read_calls = Arc::new(AtomicUsize::new(0));
    let allow_flag = Arc::new(AtomicBool::new(true));

    let server_check_calls = Arc::clone(&check_calls);
    let server_read_calls = Arc::clone(&read_calls);
    let server_allow_flag = Arc::clone(&allow_flag);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let cc = Arc::clone(&server_check_calls);
            let rc = Arc::clone(&server_read_calls);
            let af = Arc::clone(&server_allow_flag);
            tokio::spawn(async move {
                let svc = service_fn(move |req: hyper::Request<hyper::body::Incoming>| {
                    let cc = Arc::clone(&cc);
                    let rc = Arc::clone(&rc);
                    let af = Arc::clone(&af);
                    async move {
                        let raw = req.into_body().collect().await.unwrap().to_bytes();
                        let inv: Value = serde_json::from_slice(&raw).unwrap();
                        let op = inv["operation"].as_str().unwrap_or("");
                        let outcome = if op == "projects/operation/check_access" {
                            cc.fetch_add(1, Ordering::SeqCst);
                            json!({"kind": "result", "name": "ok", "value": {"allowed": af.load(Ordering::SeqCst)}})
                        } else {
                            rc.fetch_add(1, Ordering::SeqCst);
                            json!({"kind": "result", "name": "ok", "value": {"id": inv["input"]["project_id"]}})
                        };
                        let body = serde_json::to_vec(&json!({"outcome": outcome})).unwrap();
                        let mut resp = hyper::Response::new(
                            http_body_util::Full::new(bytes::Bytes::from(body)),
                        );
                        resp.headers_mut().insert(
                            "content-type",
                            HeaderValue::from_static("application/json"),
                        );
                        resp.headers_mut().insert(
                            scenery_wire::CONTRACT_HEADER,
                            HeaderValue::from_static("contract"),
                        );
                        resp.headers_mut().insert(
                            scenery_wire::IMPLEMENTATION_HEADER,
                            HeaderValue::from_static("implementation"),
                        );
                        Ok::<_, std::convert::Infallible>(resp)
                    }
                });
                let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let service: crate::plan::Service = serde_json::from_value(json!({
        "Address": "projects/service/projects",
        "Module": "projects",
        "Name": "projects",
        "Process": "projects",
        "Runtime": "go",
        "Operations": {
            "projects/operation/check_access": {"Input": "json", "Outcomes": {"result.ok": "json"}},
            "projects/operation/read_project": {"Input": "json", "Outcomes": {"result.ok": "json"}}
        },
        "Clients": {},
        "Bindings": [{
            "Address": "projects/binding/read_project",
            "Operation": "projects/operation/read_project",
            "Visibility": "public",
            "Delivery": "call",
            "Execution": "",
            "Policy": {
                "BindingAddress": "projects/binding/read_project",
                "AuthorizationStrategy": "deny_unless_allowed",
                "AuthorizationRules": [{"Effect": "allow", "Expression": "true"}],
                "AuthzCheck": {
                    "Service": "projects/service/projects",
                    "Operation": "projects/operation/check_access",
                    "ResourceKey": "project_id",
                    "Action": "read",
                    "CacheTTLNanos": 30_000_000_000u64,
                    "InvalidateOn": ["project.membership_changed"]
                },
                "TotalInvocationTimeoutNanos": 5_000_000_000u64,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            }
        }],
        "Durable": {},
        "Schedules": [],
        "Stores": {}
    }))
    .unwrap();
    let bundle = crate::plan::Bundle {
        version: 1,
        contract_revision: "contract".into(),
        host: crate::plan::HostPlan {
            name: "demo".into(),
            observability: Default::default(),
            security_headers: Default::default(),
            database_max_connections: 0,
            storage_quotas: Default::default(),
            authz_checks: Default::default(),
            workers: vec![service],
            events: vec![],
            mcp_servers: Default::default(),
            assistants: vec![],
        },
        types: Default::default(),
        programs: vec![],
        frontend: None,
        assets: vec![],
        auth: None,
        host_config_keys: vec![],
        reports: crate::plan::ReportIdentity {
            schema_revision: "sha256:test".into(),
            producer_version: "v1.0.0".into(),
        },
    };
    let warm_worker = Arc::new(crate::process::Worker::test_worker(directory.path()).unwrap());
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: std::collections::BTreeMap::from([(
            "projects".to_owned(),
            Arc::new(WorkerSlot::warm(
                directory.path().to_path_buf(),
                warm_worker.clone(),
            )),
        )]),
        retired: CancellationToken::new(),
    });
    let (_gen_tx, gen_rx) = watch::channel(Some(generation.clone()));
    let stop = CancellationToken::new();
    let host = Host::new(
        bundle,
        json!({}),
        crate::otlp::Export::default(),
        "control".into(),
        Mode::Production,
        (
            stop.clone(),
            crate::assistant::Gateway::new(None, None, &[]).unwrap(),
        ),
        gen_rx,
    )
    .unwrap();

    let make_call = |session: &str| {
        let mut call = Call::new(
            generation.clone(),
            &HeaderMap::new(),
            "GET",
            "/projects/p-1",
            Duration::from_secs(5),
        )
        .unwrap();
        call.principal = Some(crate::auth::Claims {
            user: "user-1".into(),
            tenant: "tenant-1".into(),
            session: session.into(),
            auth_method: "session".into(),
            ..Default::default()
        });
        call
    };

    let svc = &host.bundle.host.workers[0];
    let binding = &svc.bindings[0];

    // 1. First call invokes check_access and read_project, and caches the allow decision.
    let res1 = match host
        .dispatch(&make_call("sess-A"), svc, binding, json!({"project_id": "p-1"}))
        .await
    {
        Ok(res) => res,
        Err(fault) => panic!("first call allowed, got {} {}", fault.status, fault.message),
    };
    assert_eq!(res1.payload["id"], "p-1");
    assert_eq!(check_calls.load(Ordering::SeqCst), 1);
    assert_eq!(read_calls.load(Ordering::SeqCst), 1);

    // 2. Second call in same session hits AuthzCache (check_access is NOT invoked again).
    if let Err(fault) = host
        .dispatch(&make_call("sess-A"), svc, binding, json!({"project_id": "p-1"}))
        .await
    {
        panic!("cached call allowed, got {} {}", fault.status, fault.message);
    }
    assert_eq!(check_calls.load(Ordering::SeqCst), 1);
    assert_eq!(read_calls.load(Ordering::SeqCst), 2);

    // 3. Call in a different session misses cache and re-evaluates check_access.
    if let Err(fault) = host
        .dispatch(&make_call("sess-B"), svc, binding, json!({"project_id": "p-1"}))
        .await
    {
        panic!(
            "different session allowed, got {} {}",
            fault.status, fault.message
        );
    }
    assert_eq!(check_calls.load(Ordering::SeqCst), 2);
    assert_eq!(read_calls.load(Ordering::SeqCst), 3);

    // 4. Event invalidation evicts cached entries; revoked check fails with 403 and skips read_project.
    allow_flag.store(false, Ordering::SeqCst);
    host.authz_cache
        .invalidate_tenant_event("tenant-1", "project.membership_changed");
    let denied = host
        .dispatch(&make_call("sess-A"), svc, binding, json!({"project_id": "p-1"}))
        .await
        .err()
        .expect("revoked call must fail");
    assert_eq!(denied.status, 403);
    assert_eq!(check_calls.load(Ordering::SeqCst), 3);
    assert_eq!(read_calls.load(Ordering::SeqCst), 3);

    warm_worker.stop_process();
    server_task.abort();
}

#[tokio::test]
async fn object_stream_e2e_worker_returns_object_ref_over_uds() {
    use http_body_util::BodyExt;
    use hyper::service::service_fn;
    use hyper_util::rt::{TokioExecutor, TokioIo};

    let directory = tempfile::tempdir().unwrap();
    let worker_socket = directory.path().join("worker.sock");
    let listener = tokio::net::UnixListener::bind(&worker_socket).unwrap();

    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            tokio::spawn(async move {
                let svc = service_fn(move |req: hyper::Request<hyper::body::Incoming>| async move {
                    let _ = req.into_body().collect().await.unwrap();
                    let body = serde_json::to_vec(&json!({
                        "outcome": {"kind": "result", "name": "ok", "value": ""},
                        "object": {
                            "store": "storage",
                            "key": "models/scene.glb",
                            "tenant_id": "tenant-1",
                            "content_type": "model/gltf-binary",
                            "cache_control": "public, max-age=3600",
                            "content_disposition": "attachment; filename=\"scene.glb\""
                        }
                    }))
                    .unwrap();
                    let mut resp = hyper::Response::new(http_body_util::Full::new(
                        bytes::Bytes::from(body),
                    ));
                    resp.headers_mut().insert(
                        "content-type",
                        HeaderValue::from_static(scenery_wire::OBJECT_MEDIA_TYPE),
                    );
                    resp.headers_mut().insert(
                        scenery_wire::CONTRACT_HEADER,
                        HeaderValue::from_static("contract"),
                    );
                    resp.headers_mut().insert(
                        scenery_wire::IMPLEMENTATION_HEADER,
                        HeaderValue::from_static("implementation"),
                    );
                    Ok::<_, std::convert::Infallible>(resp)
                });
                let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let service: crate::plan::Service = serde_json::from_value(json!({
        "Address": "drive/service/drive",
        "Module": "drive",
        "Name": "drive",
        "Process": "drive",
        "Runtime": "go",
        "Operations": {
            "drive/operation/download": {"Input": "json", "Outcomes": {"result.ok": "bytes"}}
        },
        "Clients": {},
        "Bindings": [{
            "Address": "drive/binding/download",
            "Operation": "drive/operation/download",
            "Visibility": "public",
            "Delivery": "call",
            "Execution": "",
            "Policy": {
                "BindingAddress": "drive/binding/download",
                "AuthorizationStrategy": "public",
                "AuthorizationRules": [],
                "TotalInvocationTimeoutNanos": 5_000_000_000u64,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            }
        }],
        "Durable": {},
        "Schedules": [],
        "Stores": {"storage": "app"}
    }))
    .unwrap();
    let bundle = crate::plan::Bundle {
        version: 1,
        contract_revision: "contract".into(),
        host: crate::plan::HostPlan {
            name: "demo".into(),
            observability: Default::default(),
            security_headers: Default::default(),
            database_max_connections: 0,
            storage_quotas: Default::default(),
            authz_checks: Default::default(),
            workers: vec![service],
            events: vec![],
            mcp_servers: Default::default(),
            assistants: vec![],
        },
        types: Default::default(),
        programs: vec![],
        frontend: None,
        assets: vec![],
        auth: None,
        host_config_keys: vec![],
        reports: crate::plan::ReportIdentity {
            schema_revision: "sha256:test".into(),
            producer_version: "v1.0.0".into(),
        },
    };
    let warm_worker = Arc::new(crate::process::Worker::test_worker(directory.path()).unwrap());
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: std::collections::BTreeMap::from([(
            "drive".to_owned(),
            Arc::new(WorkerSlot::warm(
                directory.path().to_path_buf(),
                warm_worker.clone(),
            )),
        )]),
        retired: CancellationToken::new(),
    });
    let (_gen_tx, gen_rx) = watch::channel(Some(generation.clone()));
    let stop = CancellationToken::new();
    let host = Host::new(
        bundle,
        json!({}),
        crate::otlp::Export::default(),
        "control".into(),
        Mode::Production,
        (
            stop.clone(),
            crate::assistant::Gateway::new(None, None, &[]).unwrap(),
        ),
        gen_rx,
    )
    .unwrap();

    let call = Call::new(
        generation.clone(),
        &HeaderMap::new(),
        "GET",
        "/drive/scene.glb",
        Duration::from_secs(5),
    )
    .unwrap();
    let svc = &host.bundle.host.workers[0];
    let binding = &svc.bindings[0];
    let outcome = match host.dispatch(&call, svc, binding, json!({})).await {
        Ok(res) => res,
        Err(fault) => panic!("download failed: {} {}", fault.status, fault.message),
    };
    assert!(outcome.stream.is_none());
    let obj = outcome.object.expect("expected ObjectRef on outcome");
    assert_eq!(obj.store, "storage");
    assert_eq!(obj.key, "models/scene.glb");
    assert_eq!(obj.tenant_id.as_deref(), Some("tenant-1"));
    assert_eq!(obj.content_type.as_deref(), Some("model/gltf-binary"));
    assert_eq!(obj.cache_control.as_deref(), Some("public, max-age=3600"));
    assert_eq!(
        obj.content_disposition.as_deref(),
        Some("attachment; filename=\"scene.glb\"")
    );

    warm_worker.stop_process();
    server_task.abort();
}

#[tokio::test]
async fn staged_upload_e2e_passes_staged_ref_over_uds_and_cleans_up_uncommitted() {
    use http_body_util::BodyExt;
    use hyper::service::service_fn;
    use hyper_util::rt::{TokioExecutor, TokioIo};
    use sha2::{Digest, Sha256};

    let directory = tempfile::tempdir().unwrap();
    let worker_socket = directory.path().join("worker.sock");
    let listener = tokio::net::UnixListener::bind(&worker_socket).unwrap();

    let received_staged = Arc::new(std::sync::Mutex::new(None::<scenery_wire::StagedObjectRef>));
    let received_input = Arc::new(std::sync::Mutex::new(None::<Value>));
    let cap_staged = Arc::clone(&received_staged);
    let cap_input = Arc::clone(&received_input);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let cap_staged = Arc::clone(&cap_staged);
            let cap_input = Arc::clone(&cap_input);
            tokio::spawn(async move {
                let svc = service_fn(move |req: hyper::Request<hyper::body::Incoming>| {
                    let cap_staged = Arc::clone(&cap_staged);
                    let cap_input = Arc::clone(&cap_input);
                    async move {
                        let raw = req.into_body().collect().await.unwrap().to_bytes();
                        let inv: scenery_wire::Invocation = serde_json::from_slice(&raw).unwrap();
                        *cap_staged.lock().unwrap() = inv.context.staged_object.clone();
                        *cap_input.lock().unwrap() =
                            Some(serde_json::from_str(inv.input.get()).unwrap());
                        let body = serde_json::to_vec(&json!({
                            "outcome": {"kind": "result", "name": "ok", "value": {"accepted": true}}
                        }))
                        .unwrap();
                        let mut resp = hyper::Response::new(http_body_util::Full::new(
                            bytes::Bytes::from(body),
                        ));
                        resp.headers_mut().insert(
                            "content-type",
                            HeaderValue::from_static("application/json"),
                        );
                        resp.headers_mut().insert(
                            scenery_wire::CONTRACT_HEADER,
                            HeaderValue::from_static("contract"),
                        );
                        resp.headers_mut().insert(
                            scenery_wire::IMPLEMENTATION_HEADER,
                            HeaderValue::from_static("implementation"),
                        );
                        Ok::<_, std::convert::Infallible>(resp)
                    }
                });
                let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let service: crate::plan::Service = serde_json::from_value(json!({
        "Address": "drive/service/drive",
        "Module": "drive",
        "Name": "drive",
        "Process": "drive",
        "Runtime": "go",
        "Operations": {
            "drive/operation/upload": {"Input": "json", "Outcomes": {"result.ok": "json"}}
        },
        "Clients": {},
        "Bindings": [{
            "Address": "drive/binding/upload",
            "Operation": "drive/operation/upload",
            "Visibility": "public",
            "Delivery": "call",
            "Execution": "",
            "Policy": {
                "BindingAddress": "drive/binding/upload",
                "AuthorizationStrategy": "public",
                "AuthorizationRules": [],
                "TotalInvocationTimeoutNanos": 5_000_000_000u64,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            }
        }],
        "Durable": {},
        "Schedules": [],
        "Stores": {"files": "app"}
    }))
    .unwrap();
    let bundle = crate::plan::Bundle {
        version: 1,
        contract_revision: "contract".into(),
        host: crate::plan::HostPlan {
            name: "demo".into(),
            observability: Default::default(),
            security_headers: Default::default(),
            database_max_connections: 0,
            storage_quotas: Default::default(),
            authz_checks: Default::default(),
            workers: vec![service],
            events: vec![],
            mcp_servers: Default::default(),
            assistants: vec![],
        },
        types: Default::default(),
        programs: vec![],
        frontend: None,
        assets: vec![],
        auth: None,
        host_config_keys: vec![],
        reports: crate::plan::ReportIdentity {
            schema_revision: "sha256:test".into(),
            producer_version: "v1.0.0".into(),
        },
    };
    let warm_worker = Arc::new(crate::process::Worker::test_worker(directory.path()).unwrap());
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: std::collections::BTreeMap::from([(
            "drive".to_owned(),
            Arc::new(WorkerSlot::warm(
                directory.path().to_path_buf(),
                warm_worker.clone(),
            )),
        )]),
        retired: CancellationToken::new(),
    });
    let (_gen_tx, gen_rx) = watch::channel(Some(generation.clone()));
    let stop = CancellationToken::new();
    let host = Host::new(
        bundle,
        json!({}),
        crate::otlp::Export::default(),
        "control".into(),
        Mode::Production,
        (
            stop.clone(),
            crate::assistant::Gateway::new(None, None, &[]).unwrap(),
        ),
        gen_rx,
    )
    .unwrap();

    let call = Call::new(
        generation.clone(),
        &HeaderMap::new(),
        "POST",
        "/drive/upload",
        Duration::from_secs(5),
    )
    .unwrap();
    let temp_file = directory.path().join("staged-upload.tmp");
    let payload = b"zero-ram-host-staged-bytes";
    std::fs::write(&temp_file, payload).unwrap();
    let staged_ref = scenery_wire::StagedObjectRef {
        staging_id: "0123456789abcdef0123456789abcdef".into(),
        store: Some("files".into()),
        tenant_id: Some("tenant-1".into()),
        size: payload.len() as u64,
        sha256: crate::process::hex(&Sha256::digest(payload)),
        content_type: "application/octet-stream".into(),
        filename: Some("mesh.glb".into()),
    };
    let guard = host.staged_uploads.register(
        None,
        "drive/service/drive".into(),
        staged_ref.clone(),
        crate::storage::StagedBackend::LocalFile {
            path: temp_file.clone(),
            store_root: None,
            generation_id: None,
            staging_name: None,
            lease: None,
        },
        None,
    );

    let svc = &host.bundle.host.workers[0];
    let binding = &svc.bindings[0];
    let outcome = host
        .dispatch_with_upload(
            &call,
            svc,
            binding,
            json!({"content": ""}),
            None,
            Some(guard),
        )
        .await
        .ok()
        .unwrap();
    assert_eq!(outcome.payload["accepted"], true);
    assert_eq!(received_staged.lock().unwrap().as_ref(), Some(&staged_ref));
    assert_eq!(
        received_input.lock().unwrap().as_ref(),
        Some(&json!({"content": ""}))
    );

    // Non-streamed dispatch finishes the ScopeGuard and cleans up the uncommitted
    // staged file automatically before returning.
    assert!(
        !temp_file.exists(),
        "uncommitted staged upload temp file must be deleted when non-streamed dispatch completes"
    );

    warm_worker.stop_process();
    server_task.abort();
}

#[tokio::test]
async fn pre_staging_authz_and_strict_scope_and_tenant_binding_on_commit() {
    use http_body_util::BodyExt;
    use hyper::service::service_fn;
    use hyper_util::rt::TokioIo;
    use sha2::{Digest, Sha256};

    let service: crate::plan::Service = serde_json::from_value(json!({
        "Address": "drive/service/drive",
        "Module": "drive",
        "Name": "drive",
        "Process": "drive",
        "Runtime": "go",
        "Operations": {
            "drive/operation/upload": {"Input": "json", "Outcomes": {"result.ok": "json"}}
        },
        "Clients": {},
        "Bindings": [{
            "Address": "drive/binding/upload",
            "Operation": "drive/operation/upload",
            "Visibility": "public",
            "Delivery": "call",
            "Execution": "",
            "Policy": {
                "BindingAddress": "drive/binding/upload",
                "AuthorizationStrategy": "org_owner",
                "AuthorizationRules": [],
                "TotalInvocationTimeoutNanos": 5_000_000_000u64,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            }
        }],
        "Durable": {},
        "Schedules": [],
        "Stores": {"files": "app"}
    }))
    .unwrap();
    let bundle = crate::plan::Bundle {
        version: 1,
        contract_revision: "contract".into(),
        host: crate::plan::HostPlan {
            name: "demo".into(),
            observability: Default::default(),
            security_headers: Default::default(),
            database_max_connections: 0,
            storage_quotas: Default::default(),
            authz_checks: Default::default(),
            workers: vec![service],
            events: vec![],
            mcp_servers: Default::default(),
            assistants: vec![],
        },
        types: Default::default(),
        programs: vec![],
        frontend: None,
        assets: vec![],
        auth: None,
        host_config_keys: vec![],
        reports: crate::plan::ReportIdentity {
            schema_revision: "sha256:test".into(),
            producer_version: "v1.0.0".into(),
        },
    };
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: std::collections::BTreeMap::new(),
        retired: CancellationToken::new(),
    });
    let (_gen_tx, gen_rx) = watch::channel(Some(generation.clone()));
    let stop = CancellationToken::new();
    let host = Host::new(
        bundle,
        json!({}),
        crate::otlp::Export::default(),
        "control".into(),
        Mode::Production,
        (
            stop.clone(),
            crate::assistant::Gateway::new(None, None, &[]).unwrap(),
        ),
        gen_rx,
    )
    .unwrap();

    // 1. Pre-staging authorization rejects non-owner caller with 403 BEFORE staging opens.
    let mut call = Call::new(
        generation.clone(),
        &HeaderMap::new(),
        "POST",
        "/drive/upload",
        Duration::from_secs(5),
    )
    .unwrap();
    call.principal = Some(crate::auth::Claims {
        user: "u1".into(),
        tenant: "tenant-a".into(),
        org_role: "member".into(),
        ..Default::default()
    });
    let binding = &host.bundle.host.workers[0].bindings[0];
    let err = host
        .pre_authorize_http(&call, binding, &json!({}), true)
        .await
        .err()
        .expect("non-owner must fail pre-staging authz");
    assert_eq!(err.status, StatusCode::FORBIDDEN);
    // Owner passes pre-staging authz.
    call.principal.as_mut().unwrap().org_role = "owner".into();
    assert!(
        host.pre_authorize_http(&call, binding, &json!({}), true)
            .await
            .is_ok()
    );

    // 2. Non-inheritable scope_id + strict tenant match on /host/v1/storage/commit.
    let dir = tempfile::tempdir().unwrap();
    let staged_file = dir.path().join("staged.tmp");
    std::fs::write(&staged_file, b"secret-tenant-a-data").unwrap();
    let staged_ref = scenery_wire::StagedObjectRef {
        staging_id: "0123456789abcdef0123456789abcdef".into(),
        store: Some("files".into()),
        tenant_id: Some("tenant-a".into()),
        size: 20,
        sha256: crate::process::hex(&Sha256::digest(b"secret-tenant-a-data")),
        content_type: "application/octet-stream".into(),
        filename: None,
    };
    let _guard = host.staged_uploads.register(
        Some("parent-scope-id".into()),
        "drive/service/drive".into(),
        staged_ref.clone(),
        crate::storage::StagedBackend::LocalFile {
            path: staged_file.clone(),
            store_root: None,
            generation_id: None,
            staging_name: None,
            lease: None,
        },
        None,
    );

    // Register parent scope and a descended nested child scope sharing the SAME
    // invocation_id and service address, but with a distinct non-inheritable scope.id.
    let child_call = call.descend("drive/binding/child", None).ok().unwrap();
    assert_eq!(child_call.invocation_id, call.invocation_id);
    host.capability_scopes.lock().unwrap().insert(
        "parent-scope-id".into(),
        Arc::new(Scope {
            id: "parent-scope-id".into(),
            call: call.clone(),
            service: "drive/service/drive".into(),
            operation: "drive/operation/upload".into(),
            endpoint: "drive/binding/upload".into(),
            token: "tok".into(),
            cancel: CancellationToken::new(),
        }),
    );
    host.capability_scopes.lock().unwrap().insert(
        "child-scope-id".into(),
        Arc::new(Scope {
            id: "child-scope-id".into(),
            call: child_call,
            service: "drive/service/drive".into(),
            operation: "drive/operation/helper".into(),
            endpoint: "drive/binding/child".into(),
            token: "tok".into(),
            cancel: CancellationToken::new(),
        }),
    );

    // Helper to send a capability POST /host/v1/storage/commit request through Hyper Incoming.
    let send_cap = |uri: String, scope_hdr: String, body_json: Value| async move {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let (tx, rx) = tokio::sync::oneshot::channel();
        tokio::spawn(async move {
            let (socket, _) = listener.accept().await.unwrap();
            let tx = std::sync::Mutex::new(Some(tx));
            let svc = service_fn(move |req: hyper::Request<hyper::body::Incoming>| {
                if let Some(tx) = tx.lock().unwrap().take() {
                    let _ = tx.send(req);
                }
                async { Ok::<_, std::convert::Infallible>(empty(StatusCode::OK)) }
            });
            let _ = hyper::server::conn::http1::Builder::new()
                .serve_connection(TokioIo::new(socket), svc)
                .await;
        });
        tokio::spawn(async move {
            let stream = tokio::net::TcpStream::connect(addr).await.unwrap();
            let (mut sender, conn) = hyper::client::conn::http1::handshake(TokioIo::new(stream))
                .await
                .unwrap();
            tokio::spawn(conn);
            let req = hyper::Request::post(format!("http://localhost{uri}"))
                .header("authorization", "Bearer tok")
                .header(scenery_wire::SCOPE_HEADER, scope_hdr)
                .header("content-type", "application/json")
                .body(http_body_util::Full::new(Bytes::from(
                    serde_json::to_vec(&body_json).unwrap(),
                )))
                .unwrap();
            let _ = sender.send_request(req).await;
        });
        rx.await.unwrap()
    };

    // Configure an isolated runtime storage config for this test (tenant_scoped: true).
    let storage_cfg = json!({
        "kind": "scenery.storage.runtime",
        "stores": {
            "app": {
                "kind": "local",
                "root": dir.path().to_string_lossy(),
                "tenant_scoped": true
            }
        }
    })
    .to_string();
    // SAFETY: test-scoped env var read by storage::config().
    unsafe {
        std::env::set_var("SCENERY_STORAGE_CONFIG", &storage_cfg);
    }

    // Nested child scope (same invocation_id, same service, different scope_id) MUST be rejected with 404.
    let child_req = send_cap(
        "/host/v1/storage/commit?store=files&key=stolen.bin".into(),
        "child-scope-id".into(),
        json!({"staging_id": staged_ref.staging_id}),
    )
    .await;
    let child_reply = host.capability(child_req).await;
    assert_eq!(
        child_reply.status(),
        StatusCode::NOT_FOUND,
        "nested child scope must NOT access parent scope's staged upload"
    );

    // Parent scope attempting cross-tenant commit (`?tenant=tenant-victim`) MUST be rejected with 403!
    let cross_tenant_req = send_cap(
        "/host/v1/storage/commit?store=files&key=pwn.bin&tenant=tenant-victim".into(),
        "parent-scope-id".into(),
        json!({"staging_id": staged_ref.staging_id}),
    )
    .await;
    let cross_tenant_reply = host.capability(cross_tenant_req).await;
    let status = cross_tenant_reply.status();
    let body_bytes = cross_tenant_reply.into_body().collect().await.unwrap().to_bytes();
    assert_eq!(
        status,
        StatusCode::FORBIDDEN,
        "cross-tenant commit must be rejected with 403, body: {}",
        String::from_utf8_lossy(&body_bytes)
    );

    unsafe {
        std::env::remove_var("SCENERY_STORAGE_CONFIG");
    }
}

#[tokio::test]
async fn gateway_activates_staging_for_compiled_direct_route_with_non_empty_execution() {
    use http_body_util::BodyExt;
    use hyper::service::service_fn;
    use hyper_util::rt::{TokioExecutor, TokioIo};
    use sha2::{Digest, Sha256};

    let directory = tempfile::tempdir().unwrap();
    let socket_path = directory.path().join("worker.sock");
    let listener = tokio::net::UnixListener::bind(&socket_path).unwrap();
    let received_staged: Arc<std::sync::Mutex<Option<scenery_wire::StagedObjectRef>>> =
        Arc::new(std::sync::Mutex::new(None));
    let received_input: Arc<std::sync::Mutex<Option<Value>>> = Arc::new(std::sync::Mutex::new(None));
    let staged_capture = received_staged.clone();
    let input_capture = received_input.clone();

    let server_task = tokio::spawn(async move {
        while let Ok((stream, _)) = listener.accept().await {
            let staged_capture = staged_capture.clone();
            let input_capture = input_capture.clone();
            tokio::spawn(async move {
                let svc = service_fn(move |req: hyper::Request<hyper::body::Incoming>| {
                    let staged_capture = staged_capture.clone();
                    let input_capture = input_capture.clone();
                    async move {
                        let body = req.into_body().collect().await.unwrap().to_bytes();
                        let inv: scenery_wire::Invocation = serde_json::from_slice(&body).unwrap();
                        *staged_capture.lock().unwrap() = inv.context.staged_object;
                        let input: Value = serde_json::from_str(inv.input.get()).unwrap();
                        *input_capture.lock().unwrap() = Some(input);
                        let payload = serde_json::to_vec(&json!({
                            "outcome": {"kind": "result", "name": "ok", "value": {"accepted": true}}
                        }))
                        .unwrap();
                        let mut resp = hyper::Response::new(http_body_util::Full::new(Bytes::from(
                            payload,
                        )));
                        resp.headers_mut().insert(
                            "content-type",
                            HeaderValue::from_static("application/json"),
                        );
                        resp.headers_mut().insert(
                            scenery_wire::CONTRACT_HEADER,
                            HeaderValue::from_static("contract"),
                        );
                        resp.headers_mut().insert(
                            scenery_wire::IMPLEMENTATION_HEADER,
                            HeaderValue::from_static("implementation"),
                        );
                        Ok::<_, std::convert::Infallible>(resp)
                    }
                });
                let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    // Compiled direct HTTP routes always carry a non-empty `Execution` address
    // (synthesized by `http_shorthand.go` or declared `mode = "direct"`) while
    // `Durable` does NOT contain that execution.
    let service: crate::plan::Service = serde_json::from_value(json!({
        "Address": "drive/service/drive",
        "Module": "drive",
        "Name": "drive",
        "Process": "drive",
        "Runtime": "go",
        "Operations": {
            "drive/operation/upload": {"Input": "json", "Outcomes": {"result.ok": "json"}}
        },
        "Clients": {},
        "Bindings": [{
            "Address": "drive/binding/upload",
            "Operation": "drive/operation/upload",
            "Visibility": "public",
            "Delivery": "call",
            "Execution": "drive/execution/upload_direct",
            "Policy": {
                "BindingAddress": "drive/binding/upload",
                "AuthorizationStrategy": "public",
                "AuthorizationRules": [],
                "TotalInvocationTimeoutNanos": 5_000_000_000u64,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            },
            "HTTP": {
                "Method": "POST",
                "Path": "/drive/upload",
                "Access": "public",
                "PathTail": null,
                "Request": {
                    "Mappings": [],
                    "ContextMappings": [],
                    "Body": {
                        "Codec": "bytes",
                        "Target": "content",
                        "Include": [],
                        "Except": [],
                        "AcceptedMediaTypes": ["application/octet-stream"],
                        "SupportedContentEncoding": [],
                        "MaxCompressedBytes": 1048576,
                        "MaxDecompressedBytes": 1048576,
                        "Fields": [],
                        "MultipartParts": [],
                        "MaxMultipartParts": 0,
                        "Staged": true
                    }
                },
                "Responses": {
                    "result.ok": {
                        "Status": 200,
                        "Codec": "json",
                        "Media": ["application/json"],
                        "Body": {
                            "Path": [],
                            "Optional": false,
                            "DefaultEmpty": false
                        },
                        "Stream": false,
                        "Options": {
                            "MaxBytes": 0,
                            "CompressionAlgorithms": [],
                            "CompressionThreshold": 0
                        },
                        "Headers": [],
                        "Cookies": []
                    }
                }
            }
        }],
        "Durable": {},
        "Schedules": [],
        "Stores": {}
    }))
    .unwrap();
    let bundle = crate::plan::Bundle {
        version: 1,
        contract_revision: "contract".into(),
        host: crate::plan::HostPlan {
            name: "demo".into(),
            observability: Default::default(),
            security_headers: Default::default(),
            database_max_connections: 0,
            storage_quotas: Default::default(),
            authz_checks: Default::default(),
            workers: vec![service],
            events: vec![],
            mcp_servers: Default::default(),
            assistants: vec![],
        },
        types: Default::default(),
        programs: vec![],
        frontend: None,
        assets: vec![],
        auth: None,
        host_config_keys: vec![],
        reports: crate::plan::ReportIdentity {
            schema_revision: "sha256:test".into(),
            producer_version: "v1.0.0".into(),
        },
    };
    let warm_worker = Arc::new(crate::process::Worker::test_worker(directory.path()).unwrap());
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: std::collections::BTreeMap::from([(
            "drive".to_owned(),
            Arc::new(WorkerSlot::warm(
                directory.path().to_path_buf(),
                warm_worker.clone(),
            )),
        )]),
        retired: CancellationToken::new(),
    });
    let (_gen_tx, gen_rx) = watch::channel(Some(generation.clone()));
    let stop = CancellationToken::new();
    let host = Arc::new(
        Host::new(
            bundle,
            json!({}),
            crate::otlp::Export::default(),
            "control".into(),
            Mode::Production,
            (
                stop.clone(),
                crate::assistant::Gateway::new(None, None, &[]).unwrap(),
            ),
            gen_rx,
        )
        .unwrap(),
    );

    // Send a real HTTP POST request through Hyper into gateway::ingress.
    let payload = b"compiled-direct-route-staged-payload";
    let tcp = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = tcp.local_addr().unwrap();
    let (req_tx, req_rx) = tokio::sync::oneshot::channel();
    tokio::spawn(async move {
        let (socket, _) = tcp.accept().await.unwrap();
        let req_tx = std::sync::Mutex::new(Some(req_tx));
        let svc = service_fn(move |req: hyper::Request<hyper::body::Incoming>| {
            if let Some(tx) = req_tx.lock().unwrap().take() {
                let _ = tx.send(req);
            }
            async { Ok::<_, std::convert::Infallible>(empty(StatusCode::OK)) }
        });
        let _ = hyper::server::conn::http1::Builder::new()
            .serve_connection(TokioIo::new(socket), svc)
            .await;
    });
    let payload_bytes = Bytes::from_static(payload);
    tokio::spawn(async move {
        let stream = tokio::net::TcpStream::connect(addr).await.unwrap();
        let (mut sender, conn) = hyper::client::conn::http1::handshake(TokioIo::new(stream))
            .await
            .unwrap();
        tokio::spawn(conn);
        let req = hyper::Request::post("http://localhost/drive/upload")
            .header("content-type", "application/octet-stream")
            .body(http_body_util::Full::new(payload_bytes))
            .unwrap();
        let _ = sender.send_request(req).await;
    });
    let incoming_req = req_rx.await.unwrap();

    let reply = crate::gateway::ingress(&host, generation, incoming_req, false).await;
    assert_eq!(reply.status(), StatusCode::OK);
    let staged = received_staged
        .lock()
        .unwrap()
        .clone()
        .expect("gateway must activate Host staging even when binding.execution is non-empty");
    assert_eq!(staged.size, payload.len() as u64);
    assert_eq!(staged.sha256, crate::process::hex(&Sha256::digest(payload)));
    assert_eq!(
        received_input.lock().unwrap().as_ref(),
        Some(&json!({"content": ""}))
    );

    warm_worker.stop_process();
    server_task.abort();
}

#[tokio::test]
async fn mid_upload_authz_check_revocation_blocks_post_upload_dispatch() {
    use http_body_util::BodyExt;
    use hyper::service::service_fn;
    use hyper_util::rt::{TokioExecutor, TokioIo};
    use sha2::{Digest, Sha256};
    use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};

    let directory = tempfile::tempdir().unwrap();
    let socket_path = directory.path().join("worker.sock");
    let listener = tokio::net::UnixListener::bind(&socket_path).unwrap();
    let allow_authz = Arc::new(AtomicBool::new(true));
    let upload_calls = Arc::new(AtomicUsize::new(0));
    let allow_clone = allow_authz.clone();
    let uploads_clone = upload_calls.clone();

    let server_task = tokio::spawn(async move {
        while let Ok((stream, _)) = listener.accept().await {
            let allow_clone = allow_clone.clone();
            let uploads_clone = uploads_clone.clone();
            tokio::spawn(async move {
                let svc = service_fn(move |req: hyper::Request<hyper::body::Incoming>| {
                    let allow_clone = allow_clone.clone();
                    let uploads_clone = uploads_clone.clone();
                    async move {
                        let body = req.into_body().collect().await.unwrap().to_bytes();
                        let inv: scenery_wire::Invocation = serde_json::from_slice(&body).unwrap();
                        let payload = if inv.operation == "drive/operation/check_upload" {
                            let allowed = allow_clone.load(Ordering::SeqCst);
                            serde_json::to_vec(&json!({
                                "outcome": {"kind": "result", "name": "ok", "value": {"allowed": allowed}}
                            }))
                            .unwrap()
                        } else {
                            uploads_clone.fetch_add(1, Ordering::SeqCst);
                            serde_json::to_vec(&json!({
                                "outcome": {"kind": "result", "name": "ok", "value": {"accepted": true}}
                            }))
                            .unwrap()
                        };
                        let mut resp = hyper::Response::new(http_body_util::Full::new(Bytes::from(
                            payload,
                        )));
                        resp.headers_mut().insert(
                            "content-type",
                            HeaderValue::from_static("application/json"),
                        );
                        resp.headers_mut().insert(
                            scenery_wire::CONTRACT_HEADER,
                            HeaderValue::from_static("contract"),
                        );
                        resp.headers_mut().insert(
                            scenery_wire::IMPLEMENTATION_HEADER,
                            HeaderValue::from_static("implementation"),
                        );
                        Ok::<_, std::convert::Infallible>(resp)
                    }
                });
                let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let service: crate::plan::Service = serde_json::from_value(json!({
        "Address": "drive/service/drive",
        "Module": "drive",
        "Name": "drive",
        "Process": "drive",
        "Runtime": "go",
        "Operations": {
            "drive/operation/check_upload": {"Input": "json", "Outcomes": {"result.ok": "json"}},
            "drive/operation/upload": {"Input": "json", "Outcomes": {"result.ok": "json"}}
        },
        "Clients": {},
        "Bindings": [{
            "Address": "drive/binding/upload",
            "Operation": "drive/operation/upload",
            "Visibility": "public",
            "Delivery": "call",
            "Execution": "drive/execution/upload_direct",
            "Policy": {
                "BindingAddress": "drive/binding/upload",
                "AuthorizationStrategy": "deny_unless_allowed",
                "AuthorizationRules": [{"Effect": "allow", "Expression": "true"}],
                "AuthzCheck": {
                    "Service": "drive/service/drive",
                    "Operation": "drive/operation/check_upload",
                    "ResourceKey": "folder_id",
                    "Action": "upload",
                    "CacheTTLNanos": 30_000_000_000u64,
                    "InvalidateOn": ["permissions.revoked"]
                },
                "TotalInvocationTimeoutNanos": 5_000_000_000u64,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            }
        }],
        "Durable": {},
        "Schedules": [],
        "Stores": {}
    }))
    .unwrap();
    let bundle = crate::plan::Bundle {
        version: 1,
        contract_revision: "contract".into(),
        host: crate::plan::HostPlan {
            name: "demo".into(),
            observability: Default::default(),
            security_headers: Default::default(),
            database_max_connections: 0,
            storage_quotas: Default::default(),
            authz_checks: Default::default(),
            workers: vec![service],
            events: vec![],
            mcp_servers: Default::default(),
            assistants: vec![],
        },
        types: Default::default(),
        programs: vec![],
        frontend: None,
        assets: vec![],
        auth: None,
        host_config_keys: vec![],
        reports: crate::plan::ReportIdentity {
            schema_revision: "sha256:test".into(),
            producer_version: "v1.0.0".into(),
        },
    };
    let warm_worker = Arc::new(crate::process::Worker::test_worker(directory.path()).unwrap());
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: std::collections::BTreeMap::from([(
            "drive".to_owned(),
            Arc::new(WorkerSlot::warm(
                directory.path().to_path_buf(),
                warm_worker.clone(),
            )),
        )]),
        retired: CancellationToken::new(),
    });
    let (_gen_tx, gen_rx) = watch::channel(Some(generation.clone()));
    let stop = CancellationToken::new();
    let host = Host::new(
        bundle,
        json!({}),
        crate::otlp::Export::default(),
        "control".into(),
        Mode::Production,
        (
            stop.clone(),
            crate::assistant::Gateway::new(None, None, &[]).unwrap(),
        ),
        gen_rx,
    )
    .unwrap();

    let mut call = Call::new(
        generation.clone(),
        &HeaderMap::new(),
        "POST",
        "/drive/upload",
        Duration::from_secs(5),
    )
    .unwrap();
    call.principal = Some(crate::auth::Claims {
        user: "u1".into(),
        tenant: "tenant-a".into(),
        ..Default::default()
    });
    let svc = &host.bundle.host.workers[0];
    let binding = &svc.bindings[0];

    // 1. Pre-staging check succeeds while permission is active.
    host.pre_authorize_http(&call, binding, &json!({"folder_id": "f1"}), true)
        .await
        .ok()
        .expect("pre-staging authz_check should succeed before revocation");

    // 2. Simulate upload staging completing while permission is revoked mid-upload.
    allow_authz.store(false, Ordering::SeqCst);
    host.authz_cache
        .invalidate_tenant_event("tenant-a", "permissions.revoked");

    let temp_file = directory.path().join("revoked-upload.tmp");
    std::fs::write(&temp_file, b"revoked-bytes").unwrap();
    let staged_ref = scenery_wire::StagedObjectRef {
        staging_id: "fedcba9876543210fedcba9876543210".into(),
        store: None,
        tenant_id: Some("tenant-a".into()),
        size: 13,
        sha256: crate::process::hex(&Sha256::digest(b"revoked-bytes")),
        content_type: "application/octet-stream".into(),
        filename: None,
    };
    let guard = host.staged_uploads.register(
        None,
        "drive/service/drive".into(),
        staged_ref,
        crate::storage::StagedBackend::LocalFile {
            path: temp_file.clone(),
            store_root: None,
            generation_id: None,
            staging_name: None,
            lease: None,
        },
        None,
    );

    // 3. Post-upload dispatch MUST re-evaluate authz_check, reject with 403,
    //    never call the upload worker, and clean up the staged file.
    let err = host
        .dispatch_with_upload(
            &call,
            svc,
            binding,
            json!({"folder_id": "f1", "content": ""}),
            None,
            Some(guard),
        )
        .await
        .err()
        .expect("mid-upload revocation must block dispatch");
    assert_eq!(err.status, StatusCode::FORBIDDEN);
    assert_eq!(
        upload_calls.load(Ordering::SeqCst),
        0,
        "upload worker must not execute after mid-upload revocation"
    );
    assert!(
        !temp_file.exists(),
        "rejected dispatch must clean up the staged upload file"
    );

    warm_worker.stop_process();
    server_task.abort();
}

#[tokio::test]
async fn streamed_response_keeps_staged_upload_alive_until_scope_ends() {
    use http_body_util::{BodyExt, StreamBody};
    use hyper::body::Frame;
    use hyper::service::service_fn;
    use hyper_util::rt::{TokioExecutor, TokioIo};
    use sha2::{Digest, Sha256};

    let directory = tempfile::tempdir().unwrap();
    let socket_path = directory.path().join("worker.sock");
    let listener = tokio::net::UnixListener::bind(&socket_path).unwrap();
    let captured_scope: Arc<std::sync::Mutex<Option<String>>> = Arc::new(std::sync::Mutex::new(None));
    let scope_capture = captured_scope.clone();
    let (release_tx, release_rx) = tokio::sync::oneshot::channel::<()>();
    let release_rx = Arc::new(tokio::sync::Mutex::new(Some(release_rx)));

    let server_task = tokio::spawn(async move {
        while let Ok((stream, _)) = listener.accept().await {
            let scope_capture = scope_capture.clone();
            let release_rx = release_rx.clone();
            tokio::spawn(async move {
                let svc = service_fn(move |req: hyper::Request<hyper::body::Incoming>| {
                    let scope_capture = scope_capture.clone();
                    let release_rx = release_rx.clone();
                    async move {
                        let body = req.into_body().collect().await.unwrap().to_bytes();
                        let inv: scenery_wire::Invocation = serde_json::from_slice(&body).unwrap();
                        *scope_capture.lock().unwrap() = Some(inv.context.scope);

                        // Send STREAM_MEDIA_TYPE metadata immediately, then keep the
                        // worker response body open until the test releases it.
                        let meta = serde_json::to_vec(&json!({
                            "outcome": {"kind": "result", "name": "ok", "value": {}}
                        }))
                        .unwrap();
                        let mut prefix = Vec::with_capacity(4 + meta.len());
                        prefix.extend_from_slice(&(meta.len() as u32).to_be_bytes());
                        prefix.extend_from_slice(&meta);

                        let (tx, rx) = tokio::sync::mpsc::channel::<
                            Result<Frame<Bytes>, std::io::Error>,
                        >(4);
                        tx.send(Ok(Frame::data(Bytes::from(prefix)))).await.unwrap();
                        let rx_gate = release_rx.lock().await.take();
                        tokio::spawn(async move {
                            if let Some(gate) = rx_gate {
                                let _ = gate.await;
                            }
                            let _ = tx.send(Ok(Frame::data(Bytes::from_static(b"done")))).await;
                        });
                        let stream = futures_util::stream::unfold(rx, |mut rx| async move {
                            rx.recv().await.map(|item| (item, rx))
                        });
                        let mut resp = hyper::Response::new(StreamBody::new(stream));
                        resp.headers_mut().insert(
                            "content-type",
                            HeaderValue::from_static(scenery_wire::STREAM_MEDIA_TYPE),
                        );
                        resp.headers_mut()
                            .insert(scenery_wire::STREAM_SIZE_HEADER, HeaderValue::from_static("4"));
                        resp.headers_mut().insert(
                            scenery_wire::CONTRACT_HEADER,
                            HeaderValue::from_static("contract"),
                        );
                        resp.headers_mut().insert(
                            scenery_wire::IMPLEMENTATION_HEADER,
                            HeaderValue::from_static("implementation"),
                        );
                        Ok::<_, std::convert::Infallible>(resp)
                    }
                });
                let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let service: crate::plan::Service = serde_json::from_value(json!({
        "Address": "drive/service/drive",
        "Module": "drive",
        "Name": "drive",
        "Process": "drive",
        "Runtime": "go",
        "Operations": {
            "drive/operation/upload_stream": {"Input": "json", "Outcomes": {"result.ok": "json"}}
        },
        "Clients": {},
        "Bindings": [{
            "Address": "drive/binding/upload_stream",
            "Operation": "drive/operation/upload_stream",
            "Visibility": "public",
            "Delivery": "stream",
            "Execution": "drive/execution/upload_stream",
            "Policy": {
                "BindingAddress": "drive/binding/upload_stream",
                "AuthorizationStrategy": "public",
                "AuthorizationRules": [],
                "TotalInvocationTimeoutNanos": 5_000_000_000u64,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            }
        }],
        "Durable": {},
        "Schedules": [],
        "Stores": {}
    }))
    .unwrap();
    let bundle = crate::plan::Bundle {
        version: 1,
        contract_revision: "contract".into(),
        host: crate::plan::HostPlan {
            name: "demo".into(),
            observability: Default::default(),
            security_headers: Default::default(),
            database_max_connections: 0,
            storage_quotas: Default::default(),
            authz_checks: Default::default(),
            workers: vec![service],
            events: vec![],
            mcp_servers: Default::default(),
            assistants: vec![],
        },
        types: Default::default(),
        programs: vec![],
        frontend: None,
        assets: vec![],
        auth: None,
        host_config_keys: vec![],
        reports: crate::plan::ReportIdentity {
            schema_revision: "sha256:test".into(),
            producer_version: "v1.0.0".into(),
        },
    };
    let warm_worker = Arc::new(crate::process::Worker::test_worker(directory.path()).unwrap());
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: std::collections::BTreeMap::from([(
            "drive".to_owned(),
            Arc::new(WorkerSlot::warm(
                directory.path().to_path_buf(),
                warm_worker.clone(),
            )),
        )]),
        retired: CancellationToken::new(),
    });
    let (_gen_tx, gen_rx) = watch::channel(Some(generation.clone()));
    let stop = CancellationToken::new();
    let host = Host::new(
        bundle,
        json!({}),
        crate::otlp::Export::default(),
        "control".into(),
        Mode::Production,
        (
            stop.clone(),
            crate::assistant::Gateway::new(None, None, &[]).unwrap(),
        ),
        gen_rx,
    )
    .unwrap();

    let call = Call::new(
        generation.clone(),
        &HeaderMap::new(),
        "POST",
        "/drive/upload-stream",
        Duration::from_secs(5),
    )
    .unwrap();
    let temp_file = directory.path().join("streamed-staged.tmp");
    let payload = b"stream-lifetime-payload";
    std::fs::write(&temp_file, payload).unwrap();
    let staged_ref = scenery_wire::StagedObjectRef {
        staging_id: "11223344556677881122334455667788".into(),
        store: None,
        tenant_id: None,
        size: payload.len() as u64,
        sha256: crate::process::hex(&Sha256::digest(payload)),
        content_type: "application/octet-stream".into(),
        filename: None,
    };
    let guard = host.staged_uploads.register(
        None,
        "drive/service/drive".into(),
        staged_ref.clone(),
        crate::storage::StagedBackend::LocalFile {
            path: temp_file.clone(),
            store_root: None,
            generation_id: None,
            staging_name: None,
            lease: None,
        },
        None,
    );

    let svc = &host.bundle.host.workers[0];
    let binding = &svc.bindings[0];
    let outcome = host
        .dispatch_with_upload(
            &call,
            svc,
            binding,
            json!({"content": ""}),
            None,
            Some(guard),
        )
        .await
        .ok()
        .expect("streamed dispatch should return headers while stream is active");
    let stream = outcome.stream.expect("expected active response stream");
    let worker_scope_id = captured_scope
        .lock()
        .unwrap()
        .clone()
        .expect("worker must receive scope id");

    // While the streamed response Scope is active, the staged upload MUST
    // remain on disk and committable via checkout under the worker's scope!
    assert!(
        temp_file.exists(),
        "staged upload must remain alive while response stream is active"
    );
    let checkout = host
        .staged_uploads
        .checkout(&staged_ref.staging_id, &worker_scope_id, "drive/service/drive")
        .ok()
        .expect("staged upload must remain committable while streamed response scope is active");
    drop(checkout);

    // Finish reading and drop the stream so ScopeGuard ends -> staged upload cleans up!
    let _ = release_tx.send(());
    let collected = stream.collect().await.unwrap().to_bytes();
    assert_eq!(collected.as_ref(), b"done");
    assert!(
        !temp_file.exists(),
        "uncommitted staged upload must be cleaned up once the streamed response Scope ends"
    );

    warm_worker.stop_process();
    server_task.abort();
}

#[tokio::test]
async fn worker_authz_check_and_filter_share_host_cache_and_preserve_order() {
    use http_body_util::BodyExt;
    use hyper::service::service_fn;
    use hyper_util::rt::{TokioExecutor, TokioIo};
    use std::sync::atomic::{AtomicUsize, Ordering};

    let directory = tempfile::tempdir().unwrap();
    let worker_socket = directory.path().join("worker.sock");
    let listener = tokio::net::UnixListener::bind(&worker_socket).unwrap();
    let check_calls = Arc::new(AtomicUsize::new(0));
    let check_calls_srv = Arc::clone(&check_calls);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let cc = Arc::clone(&check_calls_srv);
            tokio::spawn(async move {
                let svc = service_fn(move |req: hyper::Request<hyper::body::Incoming>| {
                    let cc = Arc::clone(&cc);
                    async move {
                        let raw = req.into_body().collect().await.unwrap().to_bytes();
                        let inv: Value = serde_json::from_slice(&raw).unwrap();
                        let resource_id = inv["input"]["resource_id"].as_str().unwrap_or_default();
                        cc.fetch_add(1, Ordering::SeqCst);
                        let allowed = resource_id != "site-denied";
                        let body = serde_json::to_vec(&json!({
                            "outcome": {"kind": "result", "name": "ok", "value": {"allowed": allowed}}
                        }))
                        .unwrap();
                        let mut resp = hyper::Response::new(
                            http_body_util::Full::new(bytes::Bytes::from(body)),
                        );
                        resp.headers_mut().insert(
                            "content-type",
                            HeaderValue::from_static("application/json"),
                        );
                        resp.headers_mut().insert(
                            scenery_wire::CONTRACT_HEADER,
                            HeaderValue::from_static("contract"),
                        );
                        resp.headers_mut().insert(
                            scenery_wire::IMPLEMENTATION_HEADER,
                            HeaderValue::from_static("implementation"),
                        );
                        Ok::<_, std::convert::Infallible>(resp)
                    }
                });
                let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let service: crate::plan::Service = serde_json::from_value(json!({
        "Address": "projects/service/projects",
        "Module": "projects",
        "Name": "projects",
        "Process": "projects",
        "Runtime": "go",
        "Operations": {
            "projects/operation/check_access": {"Input": "json", "Outcomes": {"result.ok": "json"}}
        },
        "Clients": {},
        "Bindings": [],
        "Durable": {},
        "Schedules": [],
        "Stores": {}
    }))
    .unwrap();
    let check_plan: crate::plan::AuthzCheck = serde_json::from_value(json!({
        "PolicyAddress": "app/authorization/site_id_viewer",
        "Service": "projects/service/projects",
        "Operation": "projects/operation/check_access",
        "ResourceKey": "id",
        "Action": "site:viewer",
        "CacheTTLNanos": 30_000_000_000u64,
        "InvalidateOn": ["project.access_changed"]
    }))
    .unwrap();
    let bundle = crate::plan::Bundle {
        version: 1,
        contract_revision: "contract".into(),
        host: crate::plan::HostPlan {
            name: "demo".into(),
            observability: Default::default(),
            security_headers: Default::default(),
            database_max_connections: 0,
            storage_quotas: Default::default(),
            authz_checks: std::collections::BTreeMap::from([(
                "app/authorization/site_id_viewer".to_owned(),
                check_plan,
            )]),
            workers: vec![service],
            events: vec![],
            mcp_servers: Default::default(),
            assistants: vec![],
        },
        types: Default::default(),
        programs: vec![],
        frontend: None,
        assets: vec![],
        auth: None,
        host_config_keys: vec![],
        reports: crate::plan::ReportIdentity {
            schema_revision: "sha256:test".into(),
            producer_version: "v1.0.0".into(),
        },
    };
    let warm_worker = Arc::new(crate::process::Worker::test_worker(directory.path()).unwrap());
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: std::collections::BTreeMap::from([(
            "projects".to_owned(),
            Arc::new(WorkerSlot::warm(
                directory.path().to_path_buf(),
                warm_worker.clone(),
            )),
        )]),
        retired: CancellationToken::new(),
    });
    let (_gen_tx, gen_rx) = watch::channel(Some(generation.clone()));
    let stop = CancellationToken::new();
    let host = Host::new(
        bundle,
        json!({}),
        crate::otlp::Export::default(),
        "control".into(),
        Mode::Production,
        (
            stop.clone(),
            crate::assistant::Gateway::new(None, None, &[]).unwrap(),
        ),
        gen_rx,
    )
    .unwrap();

    let mut call = Call::new(
        generation.clone(),
        &HeaderMap::new(),
        "GET",
        "/house/sites",
        Duration::from_secs(5),
    )
    .unwrap();
    call.principal = Some(crate::auth::Claims {
        user: "user-1".into(),
        tenant: "tenant-1".into(),
        session: "sess-1".into(),
        auth_method: "session".into(),
        ..Default::default()
    });
    let svc = &host.bundle.host.workers[0];
    let (policy_addr, check) = host
        .resolve_authz_policy(svc, "site_id_viewer")
        .expect("short name must resolve app-level policy");
    assert_eq!(policy_addr, "app/authorization/site_id_viewer");

    // 1. Single resource check populates AuthzCache.
    assert!(
        host.evaluate_authz_resource_check(&call, policy_addr, check, "site-1", true)
            .await
            .ok()
            .expect("site-1 allowed")
    );
    assert_eq!(check_calls.load(Ordering::SeqCst), 1);

    // 2. Repeated check hits AuthzCache (zero additional worker invocations).
    assert!(
        host.evaluate_authz_resource_check(&call, policy_addr, check, "site-1", true)
            .await
            .ok()
            .expect("cached site-1 allowed")
    );
    assert_eq!(check_calls.load(Ordering::SeqCst), 1);

    // 3. Batch evaluation: only misses (site-denied, site-2) hit the worker.
    let mut allowed_out = Vec::new();
    for id in ["site-1", "site-denied", "site-2"] {
        if host
            .evaluate_authz_resource_check(&call, policy_addr, check, id, false)
            .await
            .ok()
            .expect("batch element check")
        {
            allowed_out.push(id);
        }
    }
    assert_eq!(allowed_out, vec!["site-1", "site-2"]);
    assert_eq!(check_calls.load(Ordering::SeqCst), 3);

    // 4. Domain event invalidation evicts cached entries so the next check re-evaluates.
    host.authz_cache
        .invalidate_tenant_event("tenant-1", "project.access_changed");
    assert!(
        host.evaluate_authz_resource_check(&call, policy_addr, check, "site-1", true)
            .await
            .ok()
            .expect("re-evaluated site-1 allowed")
    );
    assert_eq!(check_calls.load(Ordering::SeqCst), 4);

    warm_worker.stop_process();
    server_task.abort();
}
