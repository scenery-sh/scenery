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
        scopes: vec!["maps:read".into()],
        ..Claims::default()
    });
    assert!(Host::authorize(&call, &scoped_policy, &json!({})).is_ok());
    assert_eq!(call.principal_value()["auth_method"], "api_key");
    assert_eq!(call.principal_value()["api_key_id"], "key-1");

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
