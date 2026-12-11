package deploygen

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"scenery.sh/internal/app"
	"scenery.sh/internal/appconfig"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/graph"
	"scenery.sh/runtime"
)

func goServiceResources(module, name string, extra map[string]any) []graph.Resource {
	spec := map[string]any{"runtime": "go", "implementation": map[string]any{"constructor": "NewService"}}
	maps.Copy(spec, extra)
	svcAddr := module + "/service/" + name
	return []graph.Resource{
		{Address: svcAddr, Kind: "scenery.service", Name: name, Module: module, Origin: graph.Origin{Kind: "authored"}, Spec: spec},
		{Address: module + "/operation/ping", Kind: "scenery.operation", Name: "ping", Module: module, Origin: graph.Origin{Kind: "authored"},
			Spec: map[string]any{"service": map[string]any{"$ref": "service." + name}, "handler": map[string]any{"function": "Ping"}}},
	}
}

func minimalFixture() (*compiler.Result, app.Config, appconfig.Catalog) {
	compiled := &compiler.Result{Manifest: &graph.Manifest{Resources: goServiceResources("hello", "hello", nil)}}
	return compiled, app.Config{Name: "Hello World!"}, appconfig.Catalog{Revision: "sha256:empty"}
}

func fullFixture() (*compiler.Result, app.Config, appconfig.Catalog) {
	resources := append(goServiceResources("orders", "orders", map[string]any{"worker_group": "core"}),
		graph.Resource{Address: "billing/service/billing", Kind: "scenery.service", Name: "billing", Module: "billing", Origin: graph.Origin{Kind: "authored"}, Spec: map[string]any{"runtime": "rust"}},
		graph.Resource{Address: "orders/execution/charge_durable", Kind: "scenery.execution", Name: "charge_durable", Module: "orders", Spec: map[string]any{"mode": "durable"}},
		graph.Resource{Address: "orders/schedule/rollup", Kind: "scenery.schedule"},
		graph.Resource{Address: "billing/subscription/paid", Kind: "scenery.subscription"},
		graph.Resource{Address: "app/http_gateway/public_api", Kind: "scenery.http-gateway"},
	)
	compiled := &compiler.Result{
		SQLRequirements: compiler.SQLRequirements{{Kind: compiler.SQLDataSource, Name: "shop", Schema: "shop"}},
		Manifest:        &graph.Manifest{Resources: resources},
	}
	cfg := app.Config{Name: "shop", ID: "shop-prod",
		Database:  app.DatabaseConfig{MaxConnections: 80},
		Storage:   app.StorageConfig{Stores: map[string]app.StorageStoreConfig{"media": {Kind: "s3"}, "assets": {Kind: "local"}}},
		Frontends: map[string]app.FrontendConfig{"web": {}},
	}
	framework := appconfig.FrameworkConsumer + "/auth"
	catalog := appconfig.Catalog{Revision: "sha256:catalog", Inputs: []appconfig.Input{
		{Key: "auth.cookie_domain", Owner: framework, Type: "string", Optional: true},
		{Key: "auth.jwt_secret", Owner: framework, Type: appconfig.SecretType, Sensitive: true, Optional: true},
		{Key: "billing.max_batch", Owner: "app/module/billing", Type: "int32", Public: true},
		{Key: "billing.page_size", Owner: "app/module/billing", Type: "int", Default: json.RawMessage(`25`), Public: true},
		{Key: "billing.retries", Owner: "app/module/billing", Type: "int"},
		{Key: "billing.stripe_key", Owner: "app/module/billing", Type: appconfig.SecretType, Sensitive: true},
		{Key: "orders.optional_note", Owner: "app/module/orders", Type: "string", Optional: true},
		{Key: "orders.region", Owner: "app/module/orders", Type: "string", Public: true},
		{Key: "orders.webhook_secret", Owner: "app/module/orders", Type: appconfig.SecretType, Sensitive: true, Optional: true},
		{Key: appconfig.SQLDatabaseURLKey, Owner: appconfig.FrameworkConsumer + "/sql", Type: appconfig.SecretType, Sensitive: true, Optional: true},
	}}
	return compiled, cfg, catalog
}

// render plans and renders twice, failing unless both runs are identical.
func render(t *testing.T, fixture func() (*compiler.Result, app.Config, appconfig.Catalog), options Options) (Plan, map[string][]byte) {
	t.Helper()
	var first []File
	var plan Plan
	for run := range 2 {
		compiled, cfg, catalog := fixture()
		var err error
		if plan, err = NewPlan(compiled, cfg, catalog, options); err != nil {
			t.Fatal(err)
		}
		files, err := Render(plan)
		if err != nil {
			t.Fatal(err)
		}
		if run == 0 {
			first = files
			continue
		}
		if len(files) != len(first) {
			t.Fatalf("second render has %d files, want %d", len(files), len(first))
		}
		for i := range files {
			if files[i].Path != first[i].Path || !bytes.Equal(files[i].Data, first[i].Data) {
				t.Fatalf("render of %s is not deterministic", files[i].Path)
			}
		}
	}
	out := map[string][]byte{}
	for _, file := range first {
		out[file.Path] = file.Data
	}
	return plan, out
}

func parseYAML(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var document map[string]any
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatalf("invalid YAML: %v\n%s", err, data)
	}
	return document
}

// dig walks nested maps and lists by key or index.
func dig(t *testing.T, value any, path ...any) any {
	t.Helper()
	for _, step := range path {
		switch key := step.(type) {
		case string:
			object, ok := value.(map[string]any)
			if !ok {
				t.Fatalf("path %v: %T is not an object", path, value)
			}
			value = object[key]
		case int:
			list, ok := value.([]any)
			if !ok || key >= len(list) {
				t.Fatalf("path %v: %v has no index %d", path, value, key)
			}
			value = list[key]
		}
	}
	return value
}

func parseSnapshot(t *testing.T, data []byte) Snapshot {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var snapshot Snapshot
	if err := decoder.Decode(&snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Kind != "scenery.config.snapshot" || snapshot.AppID == "" || snapshot.Environment == "" || !strings.HasPrefix(snapshot.Revision, "sha256:") {
		t.Fatalf("snapshot identity = %+v", snapshot)
	}
	return snapshot
}

// assertSnapshotResolves substitutes every {"$env": NAME} reference the way
// scenery-kernel does (secrets as base64, values as strings) and decodes the
// result with the strict runtime snapshot decoder.
func assertSnapshotResolves(t *testing.T, data []byte) {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	resolve := func(section string, value func(name string) string) {
		for key, entry := range document[section].(map[string]any) {
			if ref, ok := entry.(map[string]any); ok {
				document[section].(map[string]any)[key] = value(ref["$env"].(string))
			}
		}
	}
	resolve("secrets", func(name string) string { return base64.StdEncoding.EncodeToString([]byte(name)) })
	resolve("values", func(name string) string { return name })
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.DecodeConfigSnapshot(encoded); err != nil {
		t.Fatalf("snapshot does not decode as scenery.config.snapshot: %v", err)
	}
}

func TestDeployComposeMinimalApp(t *testing.T) {
	plan, files := render(t, minimalFixture, Options{Format: FormatCompose, Replicas: 1})
	if got := slices.Sorted(maps.Keys(files)); !slices.Equal(got, []string{".env.example", "config.snapshot.json", "docker-compose.yml"}) {
		t.Fatalf("files = %v", got)
	}
	if plan.App != "hello-world" || plan.Image != "hello-world:latest" || plan.Database != "" {
		t.Fatalf("plan = %+v", plan)
	}
	compose := files["docker-compose.yml"]
	if !bytes.HasPrefix(compose, []byte(Marker(FormatCompose))) {
		t.Fatalf("compose lacks marker:\n%s", compose)
	}
	document := parseYAML(t, compose)
	services := dig(t, document, "services").(map[string]any)
	if len(services) != 1 || services["postgres"] != nil {
		t.Fatalf("services = %v", services)
	}
	service := services["hello-world"]
	env := dig(t, service, "environment").(map[string]any)
	if env["SCENERY_ROLE"] != "all" || env["SCENERY_REPLICA_COUNT"] != nil || env["SCENERY_CONFIG_FILE"] != ConfigPath || env["DATABASE_URL"] != nil || env["SCENERY_STORAGE_CONFIG"] != nil {
		t.Fatalf("environment = %v", env)
	}
	if dig(t, service, "ports", 0) != "4000:4000" || dig(t, service, "volumes", 0) != "./config.snapshot.json:"+ConfigPath+":ro" || dig(t, service, "read_only") != true || dig(t, service, "depends_on") != nil {
		t.Fatalf("service = %v", service)
	}
	snapshot := parseSnapshot(t, files["config.snapshot.json"])
	if len(snapshot.Values) != 0 || len(snapshot.Secrets) != 0 || snapshot.AppID != "Hello World!" {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if env := string(files[".env.example"]); strings.Count(env, "=\n") != 1 || !strings.Contains(env, "OTEL_EXPORTER_OTLP_ENDPOINT=") {
		t.Fatalf(".env.example = %s", env)
	}
}

func TestDeployComposeFullAppSplitRoles(t *testing.T) {
	plan, files := render(t, fullFixture, Options{Format: FormatCompose, Image: "registry.example.com/shop:1.0", Replicas: 2, SplitRoles: true, PostgresImage: "postgres:19"})
	if !plan.Durable || !plan.Schedules || !plan.Subscriptions || plan.Database != "shop_prod" || !slices.Equal(plan.Stores, []string{"assets", "media"}) {
		t.Fatalf("plan = %+v", plan)
	}
	document := parseYAML(t, files["docker-compose.yml"])
	ingress := dig(t, document, "services", "shop-prod-ingress")
	worker := dig(t, document, "services", "shop-prod-worker")
	for role, service := range map[string]any{"ingress": ingress, "worker": worker} {
		env := dig(t, service, "environment").(map[string]any)
		if env["SCENERY_ROLE"] != role || env["SCENERY_REPLICA_COUNT"] != "3" || dig(t, service, "image") != "registry.example.com/shop:1.0" ||
			dig(t, service, "depends_on", "postgres", "condition") != "service_healthy" ||
			!strings.Contains(env["DATABASE_URL"].(string), "${POSTGRES_PASSWORD:?") || env["BILLING_STRIPE_KEY"] != "${BILLING_STRIPE_KEY:?set BILLING_STRIPE_KEY in .env}" ||
			env["SCENERY_STORAGE_CONFIG"] == nil || env["OTEL_EXPORTER_OTLP_ENDPOINT"] != "${OTEL_EXPORTER_OTLP_ENDPOINT:-}" {
			t.Fatalf("%s service = %v", role, service)
		}
	}
	if dig(t, ingress, "ports", 0) != "4000:4000" || dig(t, ingress, "deploy") != nil || dig(t, worker, "ports") != nil || dig(t, worker, "deploy", "replicas") != 2 {
		t.Fatalf("ingress = %v, worker = %v", ingress, worker)
	}
	postgres := dig(t, document, "services", "postgres")
	if dig(t, postgres, "image") != "postgres:19" || dig(t, postgres, "healthcheck", "test", 1) != "pg_isready" ||
		dig(t, postgres, "command", 2) != "max_connections=80" || dig(t, document, "volumes", "postgres-data") == nil {
		t.Fatalf("postgres = %v", postgres)
	}
	snapshot := parseSnapshot(t, files["config.snapshot.json"])
	wantSecrets := map[string]string{"auth.jwt_secret": "AUTH_JWT_SECRET", "billing.stripe_key": "BILLING_STRIPE_KEY"}
	if len(snapshot.Secrets) != len(wantSecrets) {
		t.Fatalf("secrets = %v", snapshot.Secrets)
	}
	for key, name := range wantSecrets {
		if ref, _ := snapshot.Secrets[key].(map[string]any); ref["$env"] != name {
			t.Fatalf("secret %s = %v", key, snapshot.Secrets[key])
		}
	}
	// String-wire scalars such as int are environment references; JSON-number
	// scalars such as int32 need a literal, yet stay public once set.
	region, _ := snapshot.Values["orders.region"].(map[string]any)
	retries, _ := snapshot.Values["billing.retries"].(map[string]any)
	if region["$env"] != "ORDERS_REGION" || retries["$env"] != "BILLING_RETRIES" || snapshot.Values["billing.page_size"] != float64(25) ||
		snapshot.Values["billing.max_batch"] != nil || len(snapshot.Values) != 4 ||
		!slices.Equal(snapshot.Public, []string{"billing.max_batch", "billing.page_size", "orders.region"}) || !slices.Equal(plan.Manual, []string{"billing.max_batch"}) {
		t.Fatalf("values = %v, public = %v, manual = %v", snapshot.Values, snapshot.Public, plan.Manual)
	}
	var names []string
	for _, line := range strings.Split(string(files[".env.example"]), "\n") {
		if name, ok := strings.CutSuffix(line, "="); ok {
			names = append(names, name)
		}
	}
	if want := []string{"AUTH_JWT_SECRET", "BILLING_RETRIES", "BILLING_STRIPE_KEY", "ORDERS_REGION", "OTEL_EXPORTER_OTLP_ENDPOINT", "POSTGRES_PASSWORD", "SCENERY_STORAGE_CONFIG"}; !slices.Equal(names, want) {
		t.Fatalf(".env.example names = %v, want %v", names, want)
	}
	assertSnapshotResolves(t, files["config.snapshot.json"])
	if !strings.Contains(string(files["docker-compose.yml"]), "# Set values.billing.max_batch in the configuration snapshot") {
		t.Fatalf("compose header does not ask for the manual value")
	}
}

func TestDeployComposeRejectsScaledPublishedContainer(t *testing.T) {
	compiled, cfg, catalog := minimalFixture()
	if _, err := NewPlan(compiled, cfg, catalog, Options{Format: FormatCompose, Replicas: 2}); err == nil || !strings.Contains(err.Error(), "--split-roles") {
		t.Fatalf("error = %v", err)
	}
}

func TestDeployK8sMinimalApp(t *testing.T) {
	_, files := render(t, minimalFixture, Options{Format: FormatK8s, Replicas: 1})
	if got := slices.Sorted(maps.Keys(files)); !slices.Equal(got, []string{"configmap.yaml", "deployment.yaml", "kustomization.yaml", "secret.example.yaml", "service.yaml"}) {
		t.Fatalf("files = %v", got)
	}
	kustomization := parseYAML(t, files["kustomization.yaml"])
	if kustomization["namespace"] != nil || !slices.Equal(toStrings(kustomization["resources"]), []string{"configmap.yaml", "deployment.yaml", "service.yaml"}) {
		t.Fatalf("kustomization = %v", kustomization)
	}
	deployment := parseYAML(t, files["deployment.yaml"])
	container := dig(t, deployment, "spec", "template", "spec", "containers", 0)
	// Only telemetry is configurable, so the Secret may be absent.
	if dig(t, container, "envFrom", 0, "secretRef", "optional") != true || dig(t, deployment, "spec", "replicas") != 1 {
		t.Fatalf("deployment = %v", deployment)
	}
	configMap := parseYAML(t, files["configmap.yaml"])
	parseSnapshot(t, []byte(dig(t, configMap, "data", "config.json").(string)))
}

func TestDeployK8sFullAppSplitRoles(t *testing.T) {
	plan, files := render(t, fullFixture, Options{Format: FormatK8s, Namespace: "prod", Replicas: 3, SplitRoles: true})
	for _, path := range []string{"configmap.yaml", "deployment-ingress.yaml", "deployment-worker.yaml", "kustomization.yaml", "secret.example.yaml", "service.yaml"} {
		if !bytes.HasPrefix(files[path], []byte(Marker(FormatK8s))) {
			t.Fatalf("%s lacks the marker", path)
		}
	}
	kustomization := parseYAML(t, files["kustomization.yaml"])
	if kustomization["namespace"] != "prod" || !slices.Equal(toStrings(kustomization["resources"]), []string{"configmap.yaml", "deployment-ingress.yaml", "deployment-worker.yaml", "service.yaml"}) {
		t.Fatalf("kustomization = %v", kustomization)
	}
	for _, role := range []string{RoleIngress, RoleWorker} {
		deployment := parseYAML(t, files["deployment-"+role+".yaml"])
		pod := dig(t, deployment, "spec", "template", "spec")
		container := dig(t, pod, "containers", 0)
		env := map[string]any{}
		for _, entry := range dig(t, container, "env").([]any) {
			env[dig(t, entry, "name").(string)] = dig(t, entry, "value")
		}
		if dig(t, deployment, "metadata", "name") != "shop-prod-"+role || dig(t, deployment, "spec", "replicas") != 3 ||
			env["SCENERY_ROLE"] != role || env["SCENERY_REPLICA_COUNT"] != "6" || env["SCENERY_CONFIG_FILE"] != ConfigPath ||
			dig(t, container, "envFrom", 0, "secretRef", "name") != "shop-prod-env" || dig(t, container, "envFrom", 0, "secretRef", "optional") != false ||
			dig(t, container, "livenessProbe", "httpGet", "path") != "/healthz" || dig(t, container, "startupProbe", "httpGet", "path") != "/healthz" ||
			dig(t, container, "startupProbe", "periodSeconds") != 2 || dig(t, container, "startupProbe", "failureThreshold") != 30 || dig(t, container, "readinessProbe", "httpGet", "path") != "/readyz" ||
			dig(t, container, "readinessProbe", "httpGet", "port") != "http" || dig(t, container, "ports", 0, "containerPort") != Port {
			t.Fatalf("%s deployment = %v", role, deployment)
		}
		security := dig(t, container, "securityContext")
		if dig(t, security, "runAsNonRoot") != true || dig(t, security, "runAsUser") != 65532 || dig(t, security, "runAsGroup") != 65532 ||
			dig(t, security, "readOnlyRootFilesystem") != true || dig(t, security, "allowPrivilegeEscalation") != false || dig(t, security, "capabilities", "drop", 0) != "ALL" ||
			dig(t, pod, "terminationGracePeriodSeconds") != 30 {
			t.Fatalf("%s security = %v", role, security)
		}
		if dig(t, container, "volumeMounts", 0, "mountPath") != "/etc/scenery" || dig(t, container, "volumeMounts", 0, "readOnly") != true ||
			dig(t, pod, "volumes", 0, "configMap", "name") != "shop-prod-config" || dig(t, pod, "volumes", 1, "emptyDir") == nil ||
			dig(t, deployment, "spec", "template", "metadata", "annotations", "scenery.sh/config-revision") != plan.Snapshot.Revision {
			t.Fatalf("%s volumes = %v", role, pod)
		}
	}
	service := parseYAML(t, files["service.yaml"])
	if dig(t, service, "spec", "selector", "app.kubernetes.io/component") != RoleIngress || dig(t, service, "spec", "ports", 0, "port") != 80 || dig(t, service, "spec", "ports", 0, "targetPort") != "http" {
		t.Fatalf("service = %v", service)
	}
	secret := parseYAML(t, files["secret.example.yaml"])
	if dig(t, secret, "metadata", "namespace") != "prod" || !strings.Contains(string(files["secret.example.yaml"]), "kubectl create secret generic shop-prod-env -n prod ") ||
		!strings.Contains(string(files["kustomization.yaml"]), "kubectl apply -n prod -k") {
		t.Fatalf("secret template ignores the namespace:\n%s", files["secret.example.yaml"])
	}
	keys := slices.Sorted(maps.Keys(dig(t, secret, "stringData").(map[string]any)))
	if want := []string{"AUTH_JWT_SECRET", "BILLING_RETRIES", "BILLING_STRIPE_KEY", "DATABASE_URL", "ORDERS_REGION", "OTEL_EXPORTER_OTLP_ENDPOINT", "SCENERY_STORAGE_CONFIG"}; !slices.Equal(keys, want) {
		t.Fatalf("secret keys = %v, want %v", keys, want)
	}
}

func TestDeployNamesAreSafe(t *testing.T) {
	for input, want := range map[string]string{"Shop": "shop", "  --My_App--  ": "my-app", "9lives": "app-9lives", "": "app", strings.Repeat("a", 60): strings.Repeat("a", 40)} {
		if got := SanitizeName(input); got != want {
			t.Errorf("SanitizeName(%q) = %q, want %q", input, got, want)
		}
	}
	for input, want := range map[string]string{"billing.stripe_key": "BILLING_STRIPE_KEY", "auth.connections.gh-app.client_id": "AUTH_CONNECTIONS_GH_APP_CLIENT_ID", "scenery.token": "APP_SCENERY_TOKEN", "1x": "APP_1X",
		"database.url": "APP_DATABASE_URL_CONFIG", "billing.database_url": "APP_BILLING_DATABASE_URL_CONFIG", "postgres.password": "APP_POSTGRES_PASSWORD",
		"otel.endpoint": "APP_OTEL_ENDPOINT", "http_proxy": "APP_HTTP_PROXY", "lc.all": "APP_LC_ALL", "billing.database": "BILLING_DATABASE"} {
		if got := EnvName(input); got != want {
			t.Errorf("EnvName(%q) = %q, want %q", input, got, want)
		}
		if strings.HasSuffix(EnvName(input), "_DATABASE_URL") || EnvName(input) == "DATABASE_URL" {
			t.Errorf("EnvName(%q) = %q must never match kernel *_DATABASE_URL rule", input, EnvName(input))
		}
	}
	compiled, cfg, _ := minimalFixture()
	catalog := appconfig.Catalog{Inputs: []appconfig.Input{{Key: "a.b", Type: "string"}, {Key: "a_b", Type: "string"}}}
	if _, err := NewPlan(compiled, cfg, catalog, Options{Format: FormatK8s, Replicas: 1}); err == nil || !strings.Contains(err.Error(), "A_B") {
		t.Fatalf("colliding environment names: %v", err)
	}
}

func toStrings(value any) []string {
	list, _ := value.([]any)
	out := make([]string, len(list))
	for i, item := range list {
		out[i], _ = item.(string)
	}
	return out
}

func TestDeployEnvNamesNeverShadowRuntimeVariables(t *testing.T) {
	fixture := func() (*compiler.Result, app.Config, appconfig.Catalog) {
		compiled, cfg, _ := fullFixture()
		owner := "app/module/billing"
		return compiled, cfg, appconfig.Catalog{Revision: "sha256:c", Inputs: []appconfig.Input{
			{Key: "billing.database_url", Owner: owner, Type: appconfig.SecretType, Sensitive: true},
			{Key: "database.url", Owner: owner, Type: "url", Public: true},
			{Key: "postgres.password", Owner: owner, Type: appconfig.SecretType, Sensitive: true},
		}}
	}
	plan, files := render(t, fixture, Options{Format: FormatCompose, Replicas: 1, PostgresImage: "postgres:19"})
	url, _ := plan.Snapshot.Values["database.url"].(map[string]string)
	billing, _ := plan.Snapshot.Secrets["billing.database_url"].(map[string]string)
	password, _ := plan.Snapshot.Secrets["postgres.password"].(map[string]string)
	if url["$env"] != "APP_DATABASE_URL_CONFIG" || billing["$env"] != "APP_BILLING_DATABASE_URL_CONFIG" || password["$env"] != "APP_POSTGRES_PASSWORD" || !slices.Equal(plan.Snapshot.Public, []string{"database.url"}) {
		t.Fatalf("snapshot = %+v", plan.Snapshot)
	}
	env := string(files[".env.example"])
	if strings.Count(env, "\nPOSTGRES_PASSWORD=") != 1 || strings.Contains(env, "\nDATABASE_URL=") || !strings.Contains(env, "\nAPP_POSTGRES_PASSWORD=") {
		t.Fatalf(".env.example = %s", env)
	}
	// A delivery variable named like a configuration input is rejected, as are
	// invalid or reserved delivery variable names.
	compiled, cfg, _ := minimalFixture()
	cfg.Auth = app.AuthConfig{Enabled: true, Delivery: app.AuthDeliveryConfig{Mode: " resend ", ResendAPIKeyEnv: "MAIL_KEY"}}
	catalog := appconfig.Catalog{Inputs: []appconfig.Input{{Key: "mail.key", Owner: "app/module/mail", Type: "string"}}}
	if _, err := NewPlan(compiled, cfg, catalog, Options{Format: FormatK8s, Replicas: 1}); err == nil || !strings.Contains(err.Error(), "MAIL_KEY is defined twice") {
		t.Fatalf("duplicate environment variable: %v", err)
	}
	for _, bad := range []string{"BAD-NAME", "BAD NAME", "PATH", "SCENERY_LISTEN_ADDR", "ORDERS_DATABASE_URL", "POSTGRES_PASSWORD"} {
		cfg.Auth = app.AuthConfig{Enabled: true, Delivery: app.AuthDeliveryConfig{Mode: "resend", ResendAPIKeyEnv: bad}}
		if _, err := NewPlan(compiled, cfg, appconfig.Catalog{}, Options{Format: FormatK8s, Replicas: 1}); err == nil {
			t.Errorf("expected invalid/reserved ResendAPIKeyEnv %q to fail", bad)
		}
	}
	// Framework assistant provider key is dev-only and never blocks prod startup.
	assistantCatalog := appconfig.Catalog{Revision: "sha256:a", Inputs: []appconfig.Input{
		{Key: appconfig.AssistantProviderKey, Owner: appconfig.FrameworkConsumer + "/assistants", Type: appconfig.SecretType, Sensitive: true, Optional: true},
	}}
	assistantPlan, err := NewPlan(compiled, app.Config{Name: "assist"}, assistantCatalog, Options{Format: FormatK8s, Replicas: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := assistantPlan.Snapshot.Secrets[appconfig.AssistantProviderKey]; ok {
		t.Fatalf("assistant provider key must not be required in prod snapshot: %+v", assistantPlan.Snapshot.Secrets)
	}
	if slices.ContainsFunc(assistantPlan.RuntimeEnv(), func(v EnvVar) bool { return v.Name == "ASSISTANT_OPENAI_API_KEY" }) {
		t.Fatalf("assistant provider key must not appear in RuntimeEnv: %+v", assistantPlan.RuntimeEnv())
	}
}

func TestDeployComposeAppNamedPostgres(t *testing.T) {
	fixture := func() (*compiler.Result, app.Config, appconfig.Catalog) {
		compiled, _, catalog := fullFixture()
		return compiled, app.Config{Name: "postgres"}, catalog
	}
	_, files := render(t, fixture, Options{Format: FormatCompose, Replicas: 1, PostgresImage: "postgres:19"})
	document := parseYAML(t, files["docker-compose.yml"])
	if dig(t, document, "services", "postgres", "image") != "postgres:latest" || dig(t, document, "services", "postgres-db", "image") != "postgres:19" ||
		dig(t, document, "services", "postgres", "depends_on", "postgres-db", "condition") != "service_healthy" ||
		!strings.Contains(dig(t, document, "services", "postgres", "environment", "DATABASE_URL").(string), "@postgres-db:5432/postgres?") {
		t.Fatalf("services = %v", dig(t, document, "services"))
	}
	compiled, cfg, catalog := fullFixture()
	if _, err := NewPlan(compiled, cfg, catalog, Options{Format: FormatCompose, Replicas: 1}); err == nil || !strings.Contains(err.Error(), "PostgreSQL image") {
		t.Fatalf("missing PostgreSQL image: %v", err)
	}
}

func TestDeployDetectsInfrastructure(t *testing.T) {
	plan := func(cfg app.Config, options Options, resources ...graph.Resource) Plan {
		t.Helper()
		compiled := &compiler.Result{Manifest: &graph.Manifest{Resources: resources}}
		if cfg.Name == "" {
			cfg.Name = "infra"
		}
		got, err := NewPlan(compiled, cfg, appconfig.Catalog{}, options)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	k8s := Options{Format: FormatK8s, Replicas: 1}
	storage := plan(app.Config{Storage: app.StorageConfig{Stores: map[string]app.StorageStoreConfig{"media": {}}}}, k8s,
		graph.Resource{Kind: "scenery.data-source", Name: "uploads", Spec: map[string]any{"require_capabilities": []any{"object.read/v1"}}},
		graph.Resource{Kind: "scenery.data-source", Name: "files", Spec: map[string]any{"require_capabilities": []any{"object.write/v1"}, "config": map[string]any{"bucket": "media"}}},
		graph.Resource{Kind: "scenery.data-source", Name: "cache", Spec: map[string]any{"require_capabilities": []any{"kv.read/v1"}}})
	if !slices.Equal(storage.Stores, []string{"media", "uploads"}) || storage.Database != "" {
		t.Fatalf("storage plan = %+v", storage)
	}
	if audited := plan(app.Config{}, k8s, graph.Resource{Kind: "scenery.operation", Spec: map[string]any{"audit": map[string]any{"action": "order.create"}}}); audited.Database != "infra" {
		t.Fatalf("audited operation needs PostgreSQL: %+v", audited)
	}
	for _, kind := range []string{"scenery.schedule", "scenery.assistant"} {
		if single := plan(app.Config{}, k8s, graph.Resource{Kind: kind}); single.Database != "" {
			t.Fatalf("single replica %s needs no PostgreSQL", kind)
		}
		if scaled := plan(app.Config{}, Options{Format: FormatK8s, Replicas: 2}, graph.Resource{Kind: kind}); scaled.Database != "infra" {
			t.Fatalf("replicated %s coordinates through PostgreSQL", kind)
		}
	}
	for mode, want := range map[string]EnvVar{
		"resend":  {Name: "RESEND_API_KEY", Secret: true},
		"webhook": {Name: "SCENERY_AUTH_DELIVERY_WEBHOOK_SECRET", Secret: true, Optional: true},
	} {
		delivery := plan(app.Config{Auth: app.AuthConfig{Enabled: true, Delivery: app.AuthDeliveryConfig{Mode: mode}}}, k8s)
		index := slices.IndexFunc(delivery.RuntimeEnv(), func(variable EnvVar) bool { return variable.Name == want.Name })
		if index < 0 || delivery.RuntimeEnv()[index].Secret != want.Secret || delivery.RuntimeEnv()[index].Optional != want.Optional {
			t.Fatalf("%s delivery env = %+v", mode, delivery.RuntimeEnv())
		}
	}
	custom := plan(app.Config{Auth: app.AuthConfig{Enabled: true, Delivery: app.AuthDeliveryConfig{Mode: "resend", ResendAPIKeyEnv: "MAIL_KEY"}}}, k8s)
	if !slices.ContainsFunc(custom.RuntimeEnv(), func(variable EnvVar) bool { return variable.Name == "MAIL_KEY" }) {
		t.Fatalf("custom delivery env = %+v", custom.RuntimeEnv())
	}
}

func TestDeployRejectsExhaustedConnectionBudget(t *testing.T) {
	compiled, cfg, catalog := fullFixture()
	compiled.SQLRequirements[0].Consumers = []string{"orders/service/orders"}
	cfg.Database.MaxConnections = 40
	cfg.Auth.Enabled = true
	// 6 host + 2 Go pools (SQL + standard auth) = 8 per process; 40 / 6 = 6.
	_, err := NewPlan(compiled, cfg, catalog, Options{Format: FormatK8s, Replicas: 3, SplitRoles: true})
	if err == nil || !strings.Contains(err.Error(), "below the kernel minimum 8") || !strings.Contains(err.Error(), "--replicas") ||
		!strings.Contains(err.Error(), "--split-roles") || !strings.Contains(err.Error(), "database.max_connections") {
		t.Fatalf("error = %v", err)
	}
	if _, err := NewPlan(compiled, cfg, catalog, Options{Format: FormatK8s, Replicas: 5}); err != nil {
		t.Fatalf("40 connections fit 5 processes of 8: %v", err)
	}
	// Packed artifact mode packs ungrouped Go services into one process (2 pools, not 10),
	// excludes synthetic framework services, and accounts for dedicated_worker compute pools.
	var packedResources []graph.Resource
	for _, mod := range []string{"a", "b", "c", "d", "e"} {
		packedResources = append(packedResources, goServiceResources(mod, mod, nil)...)
	}
	packedResources = append(packedResources, graph.Resource{
		Address: "std_auth/service/auth", Kind: "scenery.service", Name: "auth", Module: "std_auth",
		Origin: graph.Origin{Kind: "framework"}, Spec: map[string]any{},
	})
	packedCompiled := &compiler.Result{
		SQLRequirements: compiler.SQLRequirements{{Kind: compiler.SQLDataSource, Name: "app", Schema: "app", Consumers: []string{"a/service/a"}}},
		Manifest:        &graph.Manifest{Resources: packedResources},
	}
	packedCfg := app.Config{Name: "packed", Database: app.DatabaseConfig{MaxConnections: 80}, Auth: app.AuthConfig{Enabled: true}}
	packedPlan, err := NewPlan(packedCompiled, packedCfg, appconfig.Catalog{}, Options{Format: FormatK8s, Replicas: 3, SplitRoles: true})
	if err != nil {
		t.Fatalf("5 packed Go services must fit 80 connections across 6 processes: %v", err)
	}
	if packedPlan.GoPools != 2 {
		t.Fatalf("packed GoPools = %d, want 2 (1 SQL + 1 auth in one packed process)", packedPlan.GoPools)
	}
	if slices.ContainsFunc(packedPlan.Services, func(s Service) bool { return s.Address == "std_auth/service/auth" }) {
		t.Fatalf("synthetic framework service leaked into plan.Services: %+v", packedPlan.Services)
	}
	// Adding a dedicated_worker durable execution spawns a separate Go compute process (+2 pools).
	packedCompiled.Manifest.Resources = append(packedCompiled.Manifest.Resources, graph.Resource{
		Address: "a/execution/heavy", Kind: "scenery.execution", Name: "heavy", Module: "a",
		Spec: map[string]any{"mode": "durable", "dedicated_worker": true, "operation": map[string]any{"$ref": "operation.ping"}},
	})
	dedicatedPlan, err := NewPlan(packedCompiled, packedCfg, appconfig.Catalog{}, Options{Format: FormatK8s, Replicas: 3, SplitRoles: true})
	if err != nil {
		t.Fatalf("dedicated_worker plan failed unexpectedly: %v", err)
	}
	if dedicatedPlan.GoPools != 4 {
		t.Fatalf("dedicated_worker GoPools = %d, want 4 (packed + compute)", dedicatedPlan.GoPools)
	}
	// Stateless apps (no PostgreSQL) omit SCENERY_REPLICA_COUNT so they can
	// scale past 13 replicas, while rejecting explicit database.max_connections < 6.
	statelessCompiled, statelessCfg, statelessCatalog := minimalFixture()
	statelessPlan, err := NewPlan(statelessCompiled, statelessCfg, statelessCatalog, Options{Format: FormatK8s, Replicas: 20, SplitRoles: true})
	if err != nil {
		t.Fatalf("stateless app should scale to 20 replicas: %v", err)
	}
	statelessFiles, err := Render(statelessPlan)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range statelessFiles {
		if strings.Contains(string(file.Data), "SCENERY_REPLICA_COUNT") {
			t.Fatalf("stateless manifest %s must not emit SCENERY_REPLICA_COUNT:\n%s", file.Path, file.Data)
		}
	}
	statelessCfg.Database.MaxConnections = 4
	if _, err := NewPlan(statelessCompiled, statelessCfg, statelessCatalog, Options{Format: FormatK8s, Replicas: 1}); err == nil || !strings.Contains(err.Error(), "below the kernel minimum 6") {
		t.Fatalf("expected error for stateless database.max_connections=4, got %v", err)
	}
}
