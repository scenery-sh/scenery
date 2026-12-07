package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/appwalk"
	"scenery.sh/internal/compiler"
	inspectdata "scenery.sh/internal/inspect"
	"scenery.sh/internal/lifecycle"
)

type generateOptions struct {
	Subject string
	AppRoot string
	Target  string
	DryRun  bool
	JSON    bool
}

type generatorExecutionPlan struct {
	Graph generatorGraphResponse
	SQLC  *sqlcGeneratorPlan
}

type generatorGraphResponse struct {
	cliPayloadIdentity
	App         inspectdata.AppRef       `json:"app"`
	Generators  []generatorRecord        `json:"generators"`
	DBArtifacts []databaseArtifactRecord `json:"db_artifacts"`
	Nodes       []lifecycle.Node         `json:"nodes"`
	sqlcPlan    *sqlcGeneratorPlan
}

type generatorRecord struct {
	ID      string   `json:"id"`
	Kind    string   `json:"kind"`
	Inputs  []string `json:"inputs,omitempty"`
	Outputs []string `json:"outputs,omitempty"`
	Tool    string   `json:"tool,omitempty"`
}

type sqlcGeneratorPlan struct {
	Record            generatorRecord
	ConfigPath        string
	SynthesizedConfig bool
	Schemas           []sqlcSchemaPlan
	MigrationSchemas  map[string]string
	Queries           []string
	ConfigBytes       []byte
	Config            sqlcConfigFile
	Contract          *compiler.Result
	InputRevision     string
	InputSnapshot     *sqlcInputSnapshot
}

type sqlcSchemaPlan struct {
	SQLCSchema string
	Engine     string
}

type databaseArtifactRecord struct {
	Service string `json:"service"`
	Engine  string `json:"engine,omitempty"`
	Kind    string `json:"kind"`
	Role    string `json:"role"`
	Path    string `json:"path"`
}

type lifecycleExecRequest struct {
	Dir     string
	Env     []string
	Program string
	Args    []string
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
}

type lifecycleHooks struct {
	runExec      func(context.Context, lifecycleExecRequest) error
	toolIdentity func(string) (string, error)
}

func defaultLifecycleHooks() lifecycleHooks {
	return lifecycleHooks{runExec: defaultRunLifecycleExec, toolIdentity: defaultLifecycleToolIdentity}
}

func (h lifecycleHooks) withDefaults() lifecycleHooks {
	if h.runExec == nil {
		h.runExec = defaultRunLifecycleExec
	}
	if h.toolIdentity == nil {
		h.toolIdentity = defaultLifecycleToolIdentity
	}
	return h
}

func defaultRunLifecycleExec(ctx context.Context, req lifecycleExecRequest) error {
	cmd := exec.CommandContext(ctx, req.Program, req.Args...)
	cmd.Dir = req.Dir
	if req.Env != nil {
		cmd.Env = req.Env
	}
	cmd.Stdin = req.Stdin
	cmd.Stdout = req.Stdout
	cmd.Stderr = req.Stderr
	return cmd.Run()
}

func generateCommand(args []string) error {
	return runGenerate(context.Background(), os.Stdout, args)
}

func runGenerate(ctx context.Context, stdout io.Writer, args []string) error {
	return runGenerateWithHooks(ctx, stdout, args, defaultLifecycleHooks())
}

func runGenerateWithHooks(ctx context.Context, stdout io.Writer, args []string, hooks lifecycleHooks) error {
	opts, err := parseGenerateArgs(args)
	if err != nil {
		return err
	}
	appRoot, cfg, hasApp, err := discoverLifecycleRoot(opts.AppRoot)
	if err != nil {
		return err
	}
	plan, err := buildGenerateExecutionPlan(appRoot, cfg, hasApp, opts)
	if err != nil {
		return err
	}
	if opts.DryRun {
		if opts.JSON && plan.SQLC != nil {
			return writeSourceResult(stdout, "json", false, plan.SQLC.Contract, plan.Graph)
		}
		return renderGeneratorPlan(stdout, opts.JSON, plan.Graph)
	}
	if err := executeGeneratorPlan(ctx, stdout, appRoot, opts, plan, hooks); err != nil {
		return err
	}
	if opts.JSON {
		execution, err := lifecycle.New(sqlcLifecycleNodes(plan.SQLC, nil))
		if err != nil {
			return err
		}
		plan.Graph.Nodes = execution.Nodes()
		return writeSourceResult(stdout, "json", false, plan.SQLC.Contract, plan.Graph)
	}
	return nil
}

func parseGenerateArgs(args []string) (generateOptions, error) {
	opts := generateOptions{Subject: "all"}
	flags := newCLIFlagSet("generate")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	flags.BoolVar(&opts.DryRun, "dry-run", false, "")
	registerJSONOutput(flags, &opts.JSON)
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return generateOptions{}, err
	}
	if len(positionals) > 0 && positionals[0] == "sqlc" {
		opts.Subject = "sqlc"
		positionals = positionals[1:]
	}
	if len(positionals) > 0 {
		return generateOptions{}, usageErrorf("unexpected argument %q", positionals[0])
	}
	return opts, nil
}

func discoverLifecycleRoot(appRootOpt string) (string, appcfg.Config, bool, error) {
	start, err := resolveAppRoot(appRootOpt)
	if err != nil {
		return "", appcfg.Config{}, false, err
	}
	if appRoot, cfg, err := appcfg.DiscoverRoot(start); err == nil {
		return appRoot, cfg, true, nil
	} else if appRootOpt != "" {
		return "", appcfg.Config{}, false, err
	}
	abs, err := filepath.Abs(start)
	if err != nil {
		return "", appcfg.Config{}, false, err
	}
	return abs, appcfg.Config{Name: filepath.Base(abs)}, false, nil
}

func buildGenerateExecutionPlan(appRoot string, cfg appcfg.Config, hasApp bool, opts generateOptions) (generatorExecutionPlan, error) {
	plan := generatorExecutionPlan{
		Graph: baseGeneratorGraph(appRoot, cfg, hasApp),
	}

	if opts.Subject == "all" || opts.Subject == "sqlc" {
		sqlcPlan, ok, err := buildSQLCGeneratorPlan(appRoot, cfg)
		if err != nil {
			return generatorExecutionPlan{}, err
		}
		if !ok {
			if opts.Subject == "sqlc" {
				return generatorExecutionPlan{}, fmt.Errorf("sqlc generator is not configured")
			}
		} else {
			plan.SQLC = sqlcPlan
			plan.Graph.sqlcPlan = sqlcPlan
			plan.Graph.Generators = append(plan.Graph.Generators, sqlcPlan.Record)
			execution, err := lifecycle.New(sqlcLifecycleNodes(sqlcPlan, nil))
			if err != nil {
				return generatorExecutionPlan{}, err
			}
			plan.Graph.Nodes = execution.Nodes()
		}
	}
	plan.Graph.DBArtifacts = buildDatabaseArtifactRecords(appRoot, plan.SQLC)
	if opts.Subject == "all" && len(plan.Graph.Generators) == 0 {
		return generatorExecutionPlan{}, fmt.Errorf("no generators are configured")
	}
	return plan, nil
}

func baseGeneratorGraph(appRoot string, cfg appcfg.Config, hasApp bool) generatorGraphResponse {
	graph := generatorGraphResponse{
		cliPayloadIdentity: newCLIPayloadIdentity("scenery.generate.plan"),
		App: inspectdata.AppRef{
			Name:       cfg.Name,
			ID:         cfg.ID,
			Root:       appRoot,
			ConfigPath: cfg.SourcePath(appRoot),
		},
		Generators:  []generatorRecord{},
		DBArtifacts: []databaseArtifactRecord{},
		Nodes:       []lifecycle.Node{},
	}
	if !hasApp {
		graph.App.ConfigPath = ""
	}
	return graph
}

func buildSQLCGeneratorPlan(appRoot string, cfg appcfg.Config) (*sqlcGeneratorPlan, bool, error) {
	contract, err := compileSQLContract(appRoot)
	if err != nil {
		return nil, false, err
	}
	plan, ok, err := buildSQLCGeneratorPlanWithRequirements(appRoot, cfg, contract.SQLRequirements)
	if err == nil && plan != nil {
		err = plan.captureInputs(appRoot, contract)
	}
	return plan, ok, err
}

func buildSQLCGeneratorPlanWithRequirements(appRoot string, cfg appcfg.Config, requirements compiler.SQLRequirements) (*sqlcGeneratorPlan, bool, error) {
	conf := cfg.Generators.SQLC
	if conf.Provider != "" && conf.Provider != "sqlc" {
		return nil, false, fmt.Errorf("unsupported sqlc generator provider %q", conf.Provider)
	}
	migrationByProjectedSchema := map[string]string{}
	ambiguousProjectedSchemas := map[string][]string{}
	for _, entry := range effectiveDatabaseMigrations(appRoot, cfg, requirements) {
		dir := filepath.ToSlash(filepath.Clean(strings.TrimSpace(entry.Directory)))
		if !safeSQLCRelative(dir) {
			continue
		}
		projected := filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(dir), "schema.sql")))
		if !safeSQLCRelative(projected) {
			continue
		}
		if existing, exists := migrationByProjectedSchema[projected]; exists && existing != dir {
			ambiguousProjectedSchemas[projected] = uniqueSorted(append(ambiguousProjectedSchemas[projected], existing, dir))
			continue
		}
		migrationByProjectedSchema[projected] = dir
	}

	var (
		configRel         string
		sqlcCfg           sqlcConfigFile
		configBytes       []byte
		synthesizedConfig bool
		err               error
	)
	if conf.AutoDiscover {
		configRel = "sqlc.yaml"
		synthesizedConfig = true
		sqlcCfg, configBytes, err = synthesizeSQLCConfig(appRoot, conf, migrationByProjectedSchema)
		if err != nil {
			return nil, false, err
		}
		if len(sqlcCfg.SQL) == 0 {
			return nil, false, nil
		}
	} else {
		configRel = firstNonEmpty(conf.Config, "sqlc.yaml")
		configPath := configRel
		if !filepath.IsAbs(configPath) {
			configPath = filepath.Join(appRoot, configPath)
		}
		configExists := pathExists(configPath)
		if !configExists && conf.Provider == "" {
			return nil, false, nil
		}
		if !configExists {
			return nil, false, fmt.Errorf("sqlc config %s does not exist", configPath)
		}
		sqlcCfg, configBytes, err = readSQLCConfigBytes(configPath)
		if err != nil {
			return nil, false, err
		}
	}
	resolveSQLCConfigReferences(&sqlcCfg, configRel)
	if err := validateSQLCCodegenRoots(sqlcCfg); err != nil {
		return nil, false, err
	}
	migrationSchemas := map[string]string{}
	var schemaPlans []sqlcSchemaPlan
	knownSchemas := map[string]bool{}
	schemaPlanIndex := map[string]int{}
	var inputs []string
	outputs := sqlcOutputRoots(sqlcCfg)
	var queries []string
	if synthesizedConfig {
		inputs = append(inputs, ".scenery.json")
	} else {
		inputs = append(inputs, filepath.ToSlash(configRel))
	}
	inputs = append(inputs, sqlcLocalPluginInputs(sqlcCfg)...)
	receipt, _ := compiler.ReadSQLCArtifactReceipt(appRoot)
	for _, block := range sqlcCfg.SQL {
		engine := normalizeSQLCEngine(block.Engine)
		for _, query := range block.Queries.Values {
			query = filepath.ToSlash(query)
			inputs = append(inputs, query)
			queries = append(queries, query)
		}
		for _, schema := range block.Schema.Values {
			schema = filepath.ToSlash(schema)
			if migDir, ok := migrationByProjectedSchema[schema]; ok {
				schemaOnDisk := pathExists(filepath.Join(appRoot, filepath.FromSlash(schema)))
				_, ownedBySQLC := receipt.Files[schema]
				if conf.ProjectMigrationSchemas || !schemaOnDisk || ownedBySQLC {
					if dirs := ambiguousProjectedSchemas[schema]; len(dirs) > 0 {
						return nil, false, fmt.Errorf("failed_precondition: multiple database.migrations directories (%s) map to projected schema %s", strings.Join(dirs, ", "), schema)
					}
					migrationSchemas[schema] = migDir
				}
			}
			if !knownSchemas[schema] {
				schemaPlans = append(schemaPlans, sqlcSchemaPlan{SQLCSchema: schema, Engine: engine})
				knownSchemas[schema] = true
				schemaPlanIndex[schema] = len(schemaPlans) - 1
			} else if idx, ok := schemaPlanIndex[schema]; ok && schemaPlans[idx].Engine == "" {
				schemaPlans[idx].Engine = engine
			}
		}
	}
	if err := validateSQLCSchemaEngines(requirements, schemaPlans); err != nil {
		return nil, false, err
	}
	for _, schema := range schemaPlans {
		if schema.SQLCSchema != "" {
			if migDir, ok := migrationSchemas[schema.SQLCSchema]; ok {
				inputs = append(inputs, migDir)
			} else {
				inputs = append(inputs, filepath.ToSlash(schema.SQLCSchema))
			}
		}
	}
	record := generatorRecord{
		ID:      "sqlc",
		Kind:    "sqlc",
		Inputs:  uniqueSorted(inputs),
		Outputs: uniqueSorted(outputs),
		Tool:    "sqlc",
	}
	return &sqlcGeneratorPlan{
		Record:            record,
		ConfigPath:        filepath.ToSlash(configRel),
		SynthesizedConfig: synthesizedConfig,
		Schemas:           schemaPlans,
		MigrationSchemas:  migrationSchemas,
		Queries:           uniqueSorted(queries),
		ConfigBytes:       configBytes,
		Config:            sqlcCfg,
	}, true, nil
}

func buildDatabaseArtifactRecords(appRoot string, sqlcPlan *sqlcGeneratorPlan) []databaseArtifactRecord {
	var records []databaseArtifactRecord
	seen := map[string]bool{}
	keepMissing := map[string]bool{}
	engineByPath := map[string]string{}
	engineByService := map[string]string{}
	if sqlcPlan != nil {
		for _, schema := range sqlcPlan.Schemas {
			engine := normalizeSQLCEngine(schema.Engine)
			service := serviceNameForDBArtifact(schema.SQLCSchema)
			if service != "" && service != "." && engine != "" {
				engineByService[service] = engine
			}
			if schema.SQLCSchema != "" && engine != "" {
				engineByPath[filepath.ToSlash(schema.SQLCSchema)] = engine
			}
		}
	}
	add := func(path, kind, role string) {
		path = strings.TrimSpace(filepath.ToSlash(path))
		if path == "" {
			return
		}
		service := serviceNameForDBArtifact(path)
		key := service + "\x00" + kind + "\x00" + role + "\x00" + path
		if seen[key] {
			return
		}
		seen[key] = true
		records = append(records, databaseArtifactRecord{
			Service: service,
			Engine:  firstNonEmpty(engineByPath[path], engineByService[service]),
			Kind:    kind,
			Role:    role,
			Path:    path,
		})
	}

	if sqlcPlan != nil {
		for _, schema := range sqlcPlan.Schemas {
			if schema.SQLCSchema != "" {
				keepMissing[filepath.ToSlash(schema.SQLCSchema)] = true
			}
			add(schema.SQLCSchema, "schema-source", "schema")
		}
		for _, query := range sqlcPlan.Queries {
			add(query, "query", "query-generation-input")
		}
	}
	for _, relDir := range discoverDBArtifactServiceDirs(appRoot) {
		relRoot := filepath.ToSlash(filepath.Join(relDir, "db"))
		add(filepath.ToSlash(filepath.Join(relRoot, "schema.hcl")), "schema-source", "schema")
		add(filepath.ToSlash(filepath.Join(relRoot, "queries.sql")), "query", "query-generation-input")
		add(filepath.ToSlash(filepath.Join(relRoot, "gen", "schema.sql")), "generated-schema", "generated-source")
		add(filepath.ToSlash(filepath.Join(relRoot, "seed.sql")), "seed", "initial-data")
	}

	filtered := records[:0]
	for _, record := range records {
		if keepMissing[record.Path] {
			filtered = append(filtered, record)
			continue
		}
		if pathExists(filepath.Join(appRoot, filepath.FromSlash(record.Path))) {
			filtered = append(filtered, record)
		}
	}
	records = filtered
	sort.Slice(records, func(i, j int) bool {
		if records[i].Service != records[j].Service {
			return records[i].Service < records[j].Service
		}
		if databaseArtifactKindRank(records[i].Kind) != databaseArtifactKindRank(records[j].Kind) {
			return databaseArtifactKindRank(records[i].Kind) < databaseArtifactKindRank(records[j].Kind)
		}
		return records[i].Path < records[j].Path
	})
	return records
}

// skipDBArtifactServiceDir keeps service-listing-specific skips ("ui" and any
// dot directory) on top of the shared appwalk policy.
// discoverDBArtifactServiceDirs returns app-root-relative service directories
// that own a db/ artifact root. Services may nest one level below a domain
// directory (for example solar/projects/db), so both depths are scanned.
func discoverDBArtifactServiceDirs(appRoot string) []string {
	var out []string
	entries, err := os.ReadDir(appRoot)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if !entry.IsDir() || skipDBArtifactServiceDir(appRoot, entry.Name()) {
			continue
		}
		if pathExists(filepath.Join(appRoot, entry.Name(), "db")) {
			out = append(out, entry.Name())
		}
		nested, err := os.ReadDir(filepath.Join(appRoot, entry.Name()))
		if err != nil {
			continue
		}
		for _, child := range nested {
			if !child.IsDir() || child.Name() == "db" {
				continue
			}
			rel := filepath.Join(entry.Name(), child.Name())
			if skipDBArtifactServiceDir(appRoot, rel) {
				continue
			}
			if pathExists(filepath.Join(appRoot, rel, "db")) {
				out = append(out, rel)
			}
		}
	}
	sort.Strings(out)
	return out
}

func skipDBArtifactServiceDir(appRoot, name string) bool {
	switch name {
	case "", ".", "..", "ui":
		return true
	}
	if strings.HasPrefix(name, ".") {
		return true
	}
	return appwalk.SkipDir(appRoot, filepath.Join(appRoot, name))
}

func serviceNameForDBArtifact(path string) string {
	parts := strings.Split(filepath.ToSlash(path), "/")
	for i, part := range parts {
		if part == "db" && i > 0 {
			return parts[i-1]
		}
	}
	if len(parts) > 0 && parts[0] != "" {
		return parts[0]
	}
	return "."
}

func databaseArtifactKindRank(kind string) int {
	switch kind {
	case "schema-source":
		return 0
	case "query":
		return 1
	case "generated-schema":
		return 2
	case "seed":
		return 3
	default:
		return 99
	}
}

type sqlcConfigFile struct {
	Version string            `yaml:"version"`
	SQL     []sqlcConfigBlock `yaml:"sql"`
	Plugins []sqlcPlugin      `yaml:"plugins"`
}

type sqlcConfigBlock struct {
	Engine  string         `yaml:"engine"`
	Schema  yamlStringList `yaml:"schema"`
	Queries yamlStringList `yaml:"queries"`
	Gen     struct {
		Go struct {
			Out string `yaml:"out"`
		} `yaml:"go"`
		JSON struct {
			Out string `yaml:"out"`
		} `yaml:"json"`
	} `yaml:"gen"`
	Codegen []struct {
		Out    string `yaml:"out"`
		Plugin string `yaml:"plugin"`
	} `yaml:"codegen"`
}

type sqlcPlugin struct {
	Name    string `yaml:"name"`
	Process struct {
		Cmd       string `yaml:"cmd"`
		LocalPath string `yaml:"-"`
	} `yaml:"process"`
	WASM struct {
		URL    string `yaml:"url"`
		SHA256 string `yaml:"sha256"`
	} `yaml:"wasm"`
}

func validateSQLCSchemaEngines(requirements compiler.SQLRequirements, schemas []sqlcSchemaPlan) error {
	for _, schema := range schemas {
		service := serviceNameForDBArtifact(schema.SQLCSchema)
		if service == "." || service == "" {
			continue
		}
		engine := normalizeSQLCEngine(schema.Engine)
		if _, ok := requirements.Binding(service); ok {
			if engine != "" && engine != "postgres" {
				return fmt.Errorf("sqlc schema %s belongs to database service %s but uses engine %q; plan 0097 is Postgres-only, set engine: postgresql", schema.SQLCSchema, service, schema.Engine)
			}
		}
	}
	return nil
}

func normalizeSQLCEngine(engine string) string {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "postgres", "postgresql":
		return "postgres"
	default:
		return strings.ToLower(strings.TrimSpace(engine))
	}
}

type yamlStringList struct {
	Values []string
}

func (l *yamlStringList) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		if strings.TrimSpace(value.Value) != "" {
			l.Values = []string{value.Value}
		}
	case yaml.SequenceNode:
		for _, item := range value.Content {
			if item.Kind != yaml.ScalarNode {
				return fmt.Errorf("expected string list item")
			}
			if strings.TrimSpace(item.Value) != "" {
				l.Values = append(l.Values, item.Value)
			}
		}
	case 0:
		return nil
	default:
		return fmt.Errorf("expected string or string list")
	}
	return nil
}

func readSQLCConfigBytes(path string) (sqlcConfigFile, []byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return sqlcConfigFile{}, nil, err
	}
	cfg, err := parseSQLCConfigBytes(path, data)
	if err != nil {
		return sqlcConfigFile{}, nil, err
	}
	return cfg, data, nil
}

func parseSQLCConfigBytes(label string, data []byte) (sqlcConfigFile, error) {
	var cfg sqlcConfigFile
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return sqlcConfigFile{}, fmt.Errorf("parse %s: %w", label, err)
	}
	if cfg.Version != "2" {
		return sqlcConfigFile{}, fmt.Errorf("invalid_request: sqlc configuration must use version 2")
	}
	return cfg, nil
}

func executeGeneratorPlan(ctx context.Context, stdout io.Writer, appRoot string, opts generateOptions, plan generatorExecutionPlan, hooks lifecycleHooks) error {
	if plan.SQLC != nil {
		if err := runSQLCGeneratorWithHooks(ctx, stdout, appRoot, plan.SQLC, opts.JSON, hooks); err != nil {
			return err
		}
	}
	return nil
}

func runSQLCGeneratorWithHooks(ctx context.Context, stdout io.Writer, appRoot string, plan *sqlcGeneratorPlan, quiet bool, hooks lifecycleHooks) error {
	return runSQLCLifecycle(ctx, stdout, appRoot, plan, quiet, hooks)
}

func renderGeneratorPlan(stdout io.Writer, jsonMode bool, graph generatorGraphResponse) error {
	if jsonMode {
		return writeInspectJSON(stdout, graph)
	}
	for _, generator := range graph.Generators {
		_, _ = fmt.Fprintf(stdout, "%s %s\n", generator.ID, generator.Kind)
		if len(generator.Outputs) > 0 {
			_, _ = fmt.Fprintf(stdout, "  outputs: %s\n", strings.Join(generator.Outputs, ", "))
		}
	}
	return nil
}

func uniqueSorted(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(filepath.ToSlash(value))
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func shellInvocation(command string) (string, []string) {
	return "/bin/sh", []string{"-c", command}
}

func overlayEnv(base []string, values map[string]string) []string {
	if len(values) == 0 {
		return append([]string(nil), base...)
	}
	env := append([]string(nil), base...)
	index := make(map[string]int, len(env))
	for i, item := range env {
		if key, _, ok := strings.Cut(item, "="); ok {
			index[key] = i
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		entry := key + "=" + values[key]
		if i, ok := index[key]; ok {
			env[i] = entry
			continue
		}
		env = append(env, entry)
	}
	return env
}
