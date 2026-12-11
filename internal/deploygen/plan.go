// Package deploygen projects a compiled Scenery application into deployment
// manifests: a Docker Compose project or a Kubernetes kustomization. It reads
// only the compiled graph, the application configuration and its
// configuration catalog, so generation needs no Docker, toolchain or network.
package deploygen

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"scenery.sh/internal/app"
	"scenery.sh/internal/appconfig"
	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/graph"
)

// Formats a plan renders.
const (
	FormatCompose = "compose"
	FormatK8s     = "k8s"
)

// Roles a scenery-kernel process runs (SCENERY_ROLE).
const (
	RoleAll     = "all"
	RoleIngress = "ingress"
	RoleWorker  = "worker"
)

const (
	// Port is the container port the OCI image's kernel listens on.
	Port = 4000
	// ConfigPath is where every container mounts the configuration snapshot.
	ConfigPath = "/etc/scenery/config.json"
	// snapshotEnvironment names the environment of a generated snapshot.
	snapshotEnvironment = "production"
	// snapshotConsumer is the consumer of a whole-host snapshot, which the
	// kernel projects per worker program.
	snapshotConsumer = "host"
	// databaseUser owns the bundled Compose PostgreSQL database.
	databaseUser = "scenery"
	// nonrootID is the distroless nonroot user and group of the OCI image.
	nonrootID = 65532
	// defaultMaxConnections is the kernel's connection budget when
	// database.max_connections is unset.
	defaultMaxConnections = 80
	// minHostConnections mirrors scenery-kernel MIN_HOST_CONNECTIONS: the
	// control, LISTEN and probe connections plus one session and one event
	// transaction connection per kernel process.
	minHostConnections = 6
)

// Options selects the deployment shape of one generation.
type Options struct {
	Format string
	// Image is the application image reference built by `scenery build --oci`.
	Image string
	// Namespace is the Kubernetes namespace; empty leaves it to kubectl.
	Namespace string
	// Replicas is the number of pods (Kubernetes) or worker containers
	// (Compose with SplitRoles) per role.
	Replicas int
	// SplitRoles runs ingress and worker roles as separate workloads.
	SplitRoles bool
	// PostgresImage is the pinned PostgreSQL image of the Compose database.
	PostgresImage string
}

// Service is one compiled runtime service of the application.
type Service struct {
	Address     string
	Runtime     string
	WorkerGroup string
}

// EnvVar is one environment variable an operator supplies.
type EnvVar struct {
	Name     string
	Secret   bool
	Optional bool
	Comment  string
}

// Snapshot is a `scenery.config.snapshot` document that scenery-kernel loads
// from SCENERY_CONFIG_FILE. Values and secrets are `{"$env": "NAME"}`
// references or declared defaults, never resolved secrets.
type Snapshot struct {
	Kind            string         `json:"kind"`
	AppID           string         `json:"app_id"`
	Environment     string         `json:"environment"`
	Revision        string         `json:"revision"`
	CatalogRevision string         `json:"catalog_revision"`
	Consumer        string         `json:"consumer"`
	Values          map[string]any `json:"values"`
	Secrets         map[string]any `json:"secrets"`
	Public          []string       `json:"public"`
}

// Plan is the deterministic deployment model of one application.
type Plan struct {
	Options
	// App is the DNS-label-safe application name used for workload names.
	App   string
	AppID string
	// Database is the PostgreSQL database name; empty when the graph needs no SQL.
	Database string
	// DatabaseMaxConnections is the configured connection budget, or 0.
	DatabaseMaxConnections int
	Durable                bool
	Schedules              bool
	Subscriptions          bool
	// GoPools is the per-process count of Go worker PostgreSQL pools the
	// kernel budgets for.
	GoPools int
	// Stores names the configured and declared object storage stores.
	Stores    []string
	Gateways  []string
	Frontends []string
	Services  []Service
	// DeliveryEnv lists the auth delivery secrets the kernel reads.
	DeliveryEnv []EnvVar
	Snapshot    Snapshot
	// Env lists the configuration snapshot's environment references, sorted.
	Env []EnvVar
	// Manual lists required non-string configuration inputs an operator
	// must set as literal JSON in the snapshot.
	Manual []string
}

// NewPlan derives the deployment plan from a valid compiled application.
func NewPlan(compiled *compiler.Result, cfg app.Config, catalog appconfig.Catalog, options Options) (Plan, error) {
	if options.Format != FormatCompose && options.Format != FormatK8s {
		return Plan{}, fmt.Errorf("unsupported deployment format %q", options.Format)
	}
	if options.Replicas < 1 {
		return Plan{}, fmt.Errorf("replicas must be at least 1")
	}
	if options.Format == FormatCompose && options.Replicas > 1 && !options.SplitRoles {
		return Plan{}, fmt.Errorf("docker compose publishes port %d from a single container; use --split-roles to scale the worker role, or --k8s", Port)
	}
	plan := Plan{Options: options, App: SanitizeName(cfg.AppID()), AppID: cfg.AppID()}
	if plan.Image == "" {
		plan.Image = plan.App + ":latest"
	}
	stores := map[string]bool{}
	for name := range cfg.Storage.Stores {
		stores[name] = true
	}
	for name := range cfg.Frontends {
		plan.Frontends = append(plan.Frontends, name)
	}
	needsDatabase := len(compiled.SQLRequirements) > 0
	sqlConsumers := map[string]bool{}
	for _, requirement := range compiled.SQLRequirements {
		for _, consumer := range requirement.Consumers {
			sqlConsumers[consumer] = true
		}
	}
	// goPrograms maps each OCI Go worker process (worker group, packed group,
	// individual service, or #compute worker) to whether it opens an SQL pool.
	goPrograms := map[string]bool{}
	goServiceProgram := map[string]string{}
	operationOwners := map[string]string{}
	coordinated := false
	if compiled.Manifest != nil {
		runtimeServices := map[string]bool{}
		totalGo, packableGo := 0, 0
		for _, service := range compiler.RuntimeServices(compiled.Manifest.Resources) {
			runtimeServices[service.Address] = true
			if cmp.Or(strings.TrimSpace(cp.StringValue(service.Spec["runtime"])), "go") != "go" {
				continue
			}
			totalGo++
			if strings.TrimSpace(cp.StringValue(service.Spec["worker_group"])) == "" &&
				strings.TrimSpace(cp.StringValue(service.Spec["isolation"])) != "process" {
				packableGo++
			}
		}
		goWorkerMode := cfg.EffectiveGoWorkerMode("artifact")
		var dedicatedExecutions []graph.Resource
		for _, resource := range compiled.Manifest.Resources {
			switch resource.Kind {
			case "scenery.execution":
				if resource.Spec["mode"] == "durable" {
					plan.Durable = true
					if dedicated, _ := resource.Spec["dedicated_worker"].(bool); dedicated {
						dedicatedExecutions = append(dedicatedExecutions, resource)
					}
				}
			case "scenery.schedule":
				plan.Schedules, coordinated = true, true
			case "scenery.assistant":
				coordinated = true
			case "scenery.subscription":
				plan.Subscriptions = true
			case "scenery.operation":
				needsDatabase = needsDatabase || auditEnabled(resource.Spec["audit"])
				if owner := resolveSpecRef(resource, resource.Spec["service"], "service"); owner != "" {
					operationOwners[resource.Address] = owner
				}
			case "scenery.data-source":
				if objectDataSource(resource.Spec) {
					config, _ := resource.Spec["config"].(map[string]any)
					bucket, _ := config["bucket"].(string)
					if bucket = strings.TrimSpace(bucket); bucket == "" {
						bucket = resource.Name
					}
					stores[bucket] = true
				}
			case "scenery.http-gateway":
				plan.Gateways = append(plan.Gateways, resource.Address)
			case "scenery.service":
				svcRuntime := strings.TrimSpace(cp.StringValue(resource.Spec["runtime"]))
				if !runtimeServices[resource.Address] && !compiler.IsExternalWorkerRuntime(svcRuntime) {
					continue
				}
				svcRuntime = cmp.Or(svcRuntime, "go")
				group := strings.TrimSpace(cp.StringValue(resource.Spec["worker_group"]))
				plan.Services = append(plan.Services, Service{Address: resource.Address, Runtime: svcRuntime, WorkerGroup: group})
				if svcRuntime == "go" {
					program := "service:" + resource.Address
					if effective := effectiveGoWorkerGroup(resource.Spec, goWorkerMode, totalGo, packableGo); effective != "" {
						program = "group:" + effective
					}
					goServiceProgram[resource.Address] = program
					goPrograms[program] = goPrograms[program] || sqlConsumers[resource.Address]
				}
			}
		}
		// Durable executions with dedicated_worker=true emit a separate Go
		// compute process that inherits its parent process's SQL pools.
		for _, execution := range dedicatedExecutions {
			operation := resolveSpecRef(execution, execution.Spec["operation"], "operation")
			owner := operationOwners[operation]
			parentProgram, ok := goServiceProgram[owner]
			if !ok {
				continue
			}
			goPrograms["compute:"+owner] = goPrograms[parentProgram]
		}
	}
	// Schedules and assistants coordinate replicas through PostgreSQL.
	needsDatabase = needsDatabase || coordinated && plan.ReplicaCount() > 1
	plan.Stores = slices.Sorted(maps.Keys(stores))
	slices.Sort(plan.Frontends)
	slices.Sort(plan.Gateways)
	slices.SortFunc(plan.Services, func(a, b Service) int { return strings.Compare(a.Address, b.Address) })
	if cfg.Auth.Enabled {
		switch strings.ToLower(strings.TrimSpace(cfg.Auth.Delivery.Mode)) {
		case "resend":
			name := cmp.Or(strings.TrimSpace(cfg.Auth.Delivery.ResendAPIKeyEnv), "RESEND_API_KEY")
			if err := validateDeliveryEnvName("auth.delivery.resend_api_key_env", name, false); err != nil {
				return Plan{}, err
			}
			plan.DeliveryEnv = []EnvVar{{Name: name, Secret: true, Comment: "Resend API key for auth email delivery"}}
		case "webhook":
			name := cmp.Or(strings.TrimSpace(cfg.Auth.Delivery.WebhookSecretEnv), "SCENERY_AUTH_DELIVERY_WEBHOOK_SECRET")
			if err := validateDeliveryEnvName("auth.delivery.webhook_secret_env", name, true); err != nil {
				return Plan{}, err
			}
			plan.DeliveryEnv = []EnvVar{{Name: name, Secret: true, Optional: true, Comment: "HMAC secret signing auth delivery webhooks"}}
		}
	}
	if needsDatabase {
		plan.Database = strings.ReplaceAll(plan.App, "-", "_")
		plan.DatabaseMaxConnections = cfg.Database.MaxConnections
		for _, sql := range goPrograms {
			if sql {
				plan.GoPools++
			}
			if cfg.Auth.Enabled {
				plan.GoPools++
			}
		}
		if err := plan.checkConnectionBudget(); err != nil {
			return Plan{}, err
		}
		if plan.Format == FormatCompose && plan.PostgresImage == "" {
			return Plan{}, fmt.Errorf("docker compose needs a PostgreSQL image for database %s", plan.Database)
		}
	} else if cfg.Database.MaxConnections > 0 && cfg.Database.MaxConnections < minHostConnections {
		return Plan{}, fmt.Errorf("database.max_connections (%d) is below the kernel minimum %d; raise or unset database.max_connections in .scenery.json", cfg.Database.MaxConnections, minHostConnections)
	}
	var err error
	if plan.Snapshot, plan.Env, plan.Manual, err = projectSnapshot(plan.AppID, catalog); err != nil {
		return Plan{}, err
	}
	names := map[string]bool{}
	for _, variable := range plan.operatorEnv() {
		if names[variable.Name] {
			return Plan{}, fmt.Errorf("environment variable %s is defined twice; rename the configuration input or auth delivery variable that maps to it", variable.Name)
		}
		names[variable.Name] = true
	}
	return plan, nil
}

// checkConnectionBudget rejects deployments whose processes cannot each get
// the kernel's minimum PostgreSQL connections, which scenery-kernel would
// otherwise refuse at startup.
func (plan Plan) checkConnectionBudget() error {
	budget := cmp.Or(plan.DatabaseMaxConnections, defaultMaxConnections)
	replicas := plan.ReplicaCount()
	perReplica := budget / replicas
	if minimum := minHostConnections + plan.GoPools; perReplica < minimum {
		return fmt.Errorf("database.max_connections (%d) across %d kernel processes gives %d connections each, below the kernel minimum %d (%d host + %d Go worker pools); "+
			"raise database.max_connections in .scenery.json, lower --replicas, or drop --split-roles", budget, replicas, perReplica, minimum, minHostConnections, plan.GoPools)
	}
	return nil
}

// auditEnabled reports whether an operation's audit spec records events,
// which the kernel stores in PostgreSQL.
func auditEnabled(spec any) bool {
	switch audit := spec.(type) {
	case bool:
		return audit
	case map[string]any:
		return len(audit) > 0
	}
	return false
}

// objectDataSource reports whether a data source binds object storage.
func objectDataSource(spec map[string]any) bool {
	capabilities, _ := spec["require_capabilities"].([]any)
	return slices.ContainsFunc(capabilities, func(capability any) bool {
		name, _ := capability.(string)
		return strings.HasPrefix(name, "object.")
	})
}

// Roles returns the workload roles in render order.
func (plan Plan) Roles() []string {
	if plan.SplitRoles {
		return []string{RoleIngress, RoleWorker}
	}
	return []string{RoleAll}
}

// RoleReplicas is the number of processes of one role.
func (plan Plan) RoleReplicas(role string) int {
	if plan.Format == FormatCompose && role == RoleIngress {
		return 1
	}
	return plan.Replicas
}

// ReplicaCount is SCENERY_REPLICA_COUNT: every kernel process across all
// roles shares one PostgreSQL connection budget, so each divides it by the
// total process count.
func (plan Plan) ReplicaCount() int {
	total := 0
	for _, role := range plan.Roles() {
		total += plan.RoleReplicas(role)
	}
	return total
}

// WorkloadName names the workload of one role.
func (plan Plan) WorkloadName(role string) string {
	if role == RoleAll {
		return plan.App
	}
	return plan.App + "-" + role
}

// DatabaseService names the bundled Compose PostgreSQL service, avoiding the
// application's own service name.
func (plan Plan) DatabaseService() string {
	if plan.App == "postgres" {
		return "postgres-db"
	}
	return "postgres"
}

// SecretName names the Kubernetes Secret every workload loads with envFrom.
func (plan Plan) SecretName() string { return plan.App + "-env" }

// ConfigMapName names the Kubernetes ConfigMap carrying the snapshot.
func (plan Plan) ConfigMapName() string { return plan.App + "-config" }

// SnapshotJSON is the indented snapshot document with a trailing newline.
func (plan Plan) SnapshotJSON() ([]byte, error) {
	data, err := json.MarshalIndent(plan.Snapshot, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// RuntimeEnv lists every variable the workloads read from the operator's
// environment or Secret: DATABASE_URL, storage, telemetry and snapshot
// references, sorted by name.
func (plan Plan) RuntimeEnv() []EnvVar {
	env := append(slices.Clone(plan.Env), plan.DeliveryEnv...)
	if plan.Database != "" {
		env = append(env, EnvVar{Name: "DATABASE_URL", Secret: true, Comment: "PostgreSQL URL shared by every role"})
	}
	if len(plan.Stores) > 0 {
		env = append(env, EnvVar{Name: "SCENERY_STORAGE_CONFIG",
			Comment: fmt.Sprintf(`storage runtime JSON {"kind":"scenery.storage.runtime","stores":{...}} for stores %s; local stores need a persistent volume`, strings.Join(plan.Stores, ", "))})
	}
	env = append(env, EnvVar{Name: "OTEL_EXPORTER_OTLP_ENDPOINT", Optional: true, Comment: "OTLP/HTTP collector base URL"})
	slices.SortFunc(env, func(a, b EnvVar) int { return strings.Compare(a.Name, b.Name) })
	return env
}

// operatorEnv lists every variable a workload's environment carries from the
// operator or the generated manifests, unsorted.
func (plan Plan) operatorEnv() []EnvVar {
	env := plan.RuntimeEnv()
	if plan.Format == FormatCompose && plan.Database != "" {
		env = append(env, EnvVar{Name: "POSTGRES_PASSWORD"})
	}
	for _, name := range []string{"SCENERY_CONFIG_FILE", "SCENERY_ROLE", "SCENERY_REPLICA_COUNT"} {
		env = append(env, EnvVar{Name: name})
	}
	return env
}

// Summary lists the detected graph capabilities as comment lines.
func (plan Plan) Summary() []string {
	var lines []string
	if plan.Database != "" {
		line := "PostgreSQL: required (database " + plan.Database
		if plan.DatabaseMaxConnections > 0 {
			line += fmt.Sprintf(", max_connections %d", plan.DatabaseMaxConnections)
		}
		lines = append(lines, line+")")
	}
	var background []string
	for _, item := range []struct {
		on   bool
		name string
	}{{plan.Durable, "durable jobs"}, {plan.Schedules, "schedules"}, {plan.Subscriptions, "event subscriptions"}} {
		if item.on {
			background = append(background, item.name)
		}
	}
	if len(background) > 0 {
		lines = append(lines, "Worker role runs: "+strings.Join(background, ", "))
	}
	if len(plan.Stores) > 0 {
		lines = append(lines, "Object storage: "+strings.Join(plan.Stores, ", "))
	}
	if len(plan.Gateways) > 0 || len(plan.Frontends) > 0 {
		lines = append(lines, "Ingress: "+strings.Join(append(slices.Clone(plan.Gateways), prefixed("frontend ", plan.Frontends)...), ", "))
	}
	for _, service := range plan.Services {
		line := "Service " + service.Address + " (" + service.Runtime
		if service.WorkerGroup != "" {
			line += ", worker group " + service.WorkerGroup
		}
		lines = append(lines, line+")")
	}
	for _, key := range plan.Manual {
		lines = append(lines, "Set values."+key+" in the configuration snapshot to a literal JSON value")
	}
	return lines
}

func prefixed(prefix string, values []string) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = prefix + value
	}
	return out
}

// projectSnapshot builds the snapshot of the configuration catalog. Secrets
// and required string values become environment references; inputs with a
// declared default carry it; optional inputs stay absent. Framework secrets
// are referenced whenever their feature is enabled, since the production
// kernel requires them (auth.jwt_secret, crypto.seal_key, provider secrets).
func projectSnapshot(appID string, catalog appconfig.Catalog) (Snapshot, []EnvVar, []string, error) {
	snapshot := Snapshot{Kind: "scenery.config.snapshot", AppID: appID, Environment: snapshotEnvironment,
		CatalogRevision: catalog.Revision, Consumer: snapshotConsumer,
		Values: map[string]any{}, Secrets: map[string]any{}, Public: []string{}}
	var env []EnvVar
	var manual []string
	names := map[string]string{}
	reference := func(input appconfig.Input) (map[string]string, error) {
		name := EnvName(input.Key)
		if previous, ok := names[name]; ok {
			return nil, fmt.Errorf("configuration inputs %s and %s both map to environment variable %s", previous, input.Key, name)
		}
		names[name] = input.Key
		comment := "configuration secret " + input.Key
		if !input.Sensitive {
			comment = "configuration value " + input.Key + " (" + input.Type + ")"
		}
		env = append(env, EnvVar{Name: name, Secret: input.Sensitive, Comment: comment})
		return map[string]string{"$env": name}, nil
	}
	framework := func(input appconfig.Input) bool {
		return strings.HasPrefix(input.Owner, appconfig.FrameworkConsumer+"/")
	}
	for _, input := range catalog.Inputs {
		var value any
		switch {
		case input.Sensitive:
			if input.Key == appconfig.SQLDatabaseURLKey || input.Key == appconfig.CryptoSealKeyPrevious || input.Key == appconfig.AssistantProviderKey || (!input.Required() && !framework(input)) {
				continue
			}
			ref, err := reference(input)
			if err != nil {
				return Snapshot{}, nil, nil, err
			}
			snapshot.Secrets[input.Key] = ref
			continue
		case input.Default != nil:
			value = input.Default
		case input.Required() && !appconfig.StringWire(input):
			value, manual = nil, append(manual, input.Key)
		case input.Required() || (framework(input) && strings.HasSuffix(input.Key, "client_id")):
			ref, err := reference(input)
			if err != nil {
				return Snapshot{}, nil, nil, err
			}
			value = ref
		default:
			continue
		}
		snapshot.Values[input.Key] = value
		if input.Public {
			snapshot.Public = append(snapshot.Public, input.Key)
		}
	}
	slices.SortFunc(env, func(a, b EnvVar) int { return strings.Compare(a.Name, b.Name) })
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return Snapshot{}, nil, nil, err
	}
	sum := sha256.Sum256(encoded)
	snapshot.Revision = "sha256:" + hex.EncodeToString(sum[:])
	return snapshot, env, manual, nil
}

// reservedEnvNames are variables the kernel, its PostgreSQL client or the
// process environment read themselves.
var reservedEnvNames = map[string]bool{
	"DATABASE_URL": true, "HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
	"LD_LIBRARY_PATH": true, "DYLD_LIBRARY_PATH": true, "DYLD_FALLBACK_LIBRARY_PATH": true, "PATH": true, "HOME": true, "TMPDIR": true,
}

// reservedEnvPrefixes are variable families owned by Scenery, the bundled
// PostgreSQL image, OpenTelemetry and the C runtime.
var reservedEnvPrefixes = []string{"SCENERY_", "POSTGRES_", "OTEL_", "XDG_", "LC_"}

// envVarIdentifierPattern matches valid POSIX environment variable names.
var envVarIdentifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// effectiveGoWorkerGroup mirrors the artifact OCI worker packaging rules so
// deploygen counts the exact Go worker processes scenery-kernel launches.
func effectiveGoWorkerGroup(spec map[string]any, mode string, totalGo, packableGo int) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "monolith":
		if totalGo > 1 {
			return "dev-monolith"
		}
		return strings.TrimSpace(cp.StringValue(spec["worker_group"]))
	case "isolated":
		return strings.TrimSpace(cp.StringValue(spec["worker_group"]))
	default:
		if explicit := strings.TrimSpace(cp.StringValue(spec["worker_group"])); explicit != "" {
			return explicit
		}
		if strings.TrimSpace(cp.StringValue(spec["isolation"])) == "process" {
			return ""
		}
		if packableGo > 1 {
			return "packed"
		}
		return ""
	}
}

func resolveSpecRef(owner graph.Resource, value any, kind string) string {
	ref := cp.RefString(value)
	if ref == "" {
		ref = cp.StringValue(value)
	}
	return cp.ResolveResourceRef(owner, ref, kind)
}

func validateDeliveryEnvName(field, name string, allowDefaultWebhook bool) error {
	if !envVarIdentifierPattern.MatchString(name) {
		return fmt.Errorf("%s %q is not a valid environment variable name", field, name)
	}
	if allowDefaultWebhook && name == "SCENERY_AUTH_DELIVERY_WEBHOOK_SECRET" {
		return nil
	}
	if reservedEnvNames[name] || strings.HasSuffix(name, "_DATABASE_URL") ||
		slices.ContainsFunc(reservedEnvPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
		return fmt.Errorf("%s %q collides with a reserved runtime environment variable", field, name)
	}
	return nil
}

// EnvName maps a configuration key such as billing.stripe_key to the
// environment variable BILLING_STRIPE_KEY. Names that start with a digit or
// collide with reserved runtime variables take an APP_ prefix; names ending
// with DATABASE_URL also take a _CONFIG suffix so they never match the
// kernel's <SCHEMA>_DATABASE_URL worker pass-through rule.
func EnvName(key string) string {
	var out strings.Builder
	for _, r := range strings.ToUpper(key) {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			out.WriteRune(r)
		} else {
			out.WriteByte('_')
		}
	}
	name := out.String()
	if name == "DATABASE_URL" || strings.HasSuffix(name, "_DATABASE_URL") {
		return "APP_" + name + "_CONFIG"
	}
	if name == "" || name[0] >= '0' && name[0] <= '9' || reservedEnvNames[name] ||
		slices.ContainsFunc(reservedEnvPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
		name = "APP_" + name
	}
	return name
}

// SanitizeName turns an application id into a lowercase DNS label of at most
// 40 bytes, leaving room for role and resource suffixes.
func SanitizeName(name string) string {
	var out strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			out.WriteRune(r)
			dash = false
		} else if !dash && out.Len() > 0 {
			out.WriteByte('-')
			dash = true
		}
	}
	label := strings.Trim(out.String(), "-")
	if label == "" || label[0] >= '0' && label[0] <= '9' {
		label = "app-" + label
	}
	if len(label) > 40 {
		label = label[:40]
	}
	return strings.Trim(label, "-")
}
