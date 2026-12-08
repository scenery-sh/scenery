package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"scenery.sh/internal/app"
	"scenery.sh/internal/build"
	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/postgresdb"
	"scenery.sh/internal/pythonbuild"
	"scenery.sh/internal/rustbuild"
	"scenery.sh/internal/workerplan"
	workerruntime "scenery.sh/runtime"
)

type workerBuildCommand struct {
	Process      string   `json:"process"`
	Module       string   `json:"module"`
	Directory    string   `json:"directory"`
	Workspace    string   `json:"workspace,omitempty"`
	Program      string   `json:"program"`
	Args         []string `json:"args"`
	Environment  []string `json:"environment"`
	Roots        []string `json:"roots,omitempty"`
	Owners       []string `json:"owners,omitempty"`
	Dependencies []string `json:"dependencies,omitempty"`
}

type workerRebuildPlan struct {
	Generated       []string                 `json:"generated,omitempty"`
	Roots           []string                 `json:"roots,omitempty"`
	Declarations    map[string]bool          `json:"declarations"`
	Commands        []workerBuildCommand     `json:"commands"`
	Programs        []workerLaunchProgram    `json:"programs"`
	SourceDigest    string                   `json:"source_digest"`
	HasMigrations   bool                     `json:"has_migrations,omitempty"`
	SQLRequirements compiler.SQLRequirements `json:"sql_requirements,omitempty"`
	JSDependencies  []string                 `json:"js_dependencies,omitempty"`
	GoInputs        []string                 `json:"go_inputs,omitempty"`
	GoWorkspace     string                   `json:"go_workspace,omitempty"`
	RustWorkspace   string                   `json:"rust_workspace,omitempty"`
	HostConfig      json.RawMessage          `json:"host_config"`
}

func (dev *workerDevelopment) project(bundle workerBundle) (workerRebuildPlan, error) {
	plan := workerRebuildPlan{
		Generated: dev.watch.generated, Roots: dev.watch.roots, Declarations: dev.declarations, SourceDigest: workerSourceDigest(dev.applied),
		JSDependencies: dev.jsDependencies(),
		Commands:       []workerBuildCommand{}, Programs: []workerLaunchProgram{},
	}
	if dev.compiled != nil && len(dev.compiled.SQLRequirements) > 0 {
		if len(dev.cfg.Database.Migrations) > 0 || dev.cfg.Database.MigrationsAutoDiscover {
			if dev.cfg.Database.MigrationsAutoDiscover {
				if _, migErr := discoverDBMigrationPlans(dev.watch.root, dev.cfg, dev.compiled.SQLRequirements); migErr != nil {
					return plan, migErr
				}
			}
			plan.HasMigrations = true
			plan.SQLRequirements = dev.compiled.SQLRequirements
		}
	}
	var err error
	plan.HostConfig, err = json.Marshal(struct {
		Host     workerHostPlan
		Auth     *workerplan.StandardAuth
		Keys     []string
		Snapshot *workerruntime.ConfigSnapshot
	}{bundle.Host, bundle.Auth, bundle.HostConfigKeys, projectWorkerConfig(bundle.config, "host", bundle.HostConfigKeys)})
	if err != nil {
		return plan, err
	}
	if workspace := dev.goWorkspace; workspace != nil {
		plan.GoInputs = workspace.SourceFiles
		plan.GoWorkspace, err = filepath.EvalSymlinks(workspace.Dir)
		if err != nil {
			return plan, err
		}
	}
	if len(dev.rust.services) != 0 {
		plan.RustWorkspace = filepath.Join(dev.watch.root, ".scenery", "rust", "snapshot")
	}
	bundle.setWorkerConfig()
	lookedUp := make(map[string]string, 4)
	for _, program := range bundle.Programs {
		launch, err := projectWorkerLaunch(program)
		if err != nil {
			return plan, err
		}
		plan.Programs = append(plan.Programs, launch)
		service := slices.IndexFunc(bundle.Host.Workers, func(service workerplan.WorkerServicePlan) bool {
			return service.Address == program.Service || service.Process == program.Process || slices.Contains(program.Services, service.Address)
		})
		if service < 0 {
			return plan, fmt.Errorf("missing worker service %s", program.Service)
		}
		command := workerBuildCommand{Process: program.Process, Module: bundle.Host.Workers[service].Module}
		switch program.Runtime {
		case "go":
			command.Program, command.Directory, command.Environment = "go", plan.GoWorkspace, dev.goWorkspace.GoEnvironment
			command.Args, command.Roots, err = build.DevelopmentWorkerCommand(dev.goWorkspace, firstNonEmpty(program.BuildTarget, program.Service), program.Identity.ContractRevision)
		case "rust":
			command.Program = "cargo"
			target := dev.rust.selection[program.Service]
			command.Workspace = target.Workspace
			command.Directory, command.Args, command.Environment, command.Roots, command.Owners, err =
				dev.rust.inputs.DevelopmentCommand(dev.watch.root, target)
		case "js", "ts":
			index := slices.IndexFunc(dev.js, func(item workerJSBuild) bool { return item.program.Service == program.Service })
			target := dev.js[index].service
			command.Program = "bun"
			command.Directory, command.Workspace = target.Directory, target.Workspace
			command.Environment = envpolicy.Environ()
			command.Dependencies = dev.filterExplicit(dev.js[index].dependencies)
			entry := filepath.Join(dev.watch.root, target.Directory, "scenerycontract", "main.ts")
			command.Args = []string{"build", "--no-env-file", "--target=bun", "--packages=bundle", "--outfile={output}", "--metafile={metafile}",
				"--compile", "--no-compile-autoload-dotenv", "--no-compile-autoload-bunfig", entry}
		case "python":
			index := slices.IndexFunc(dev.python, func(item workerPythonBuild) bool { return item.program.Service == program.Service })
			target := dev.python[index].service
			interpreter := dev.python[index].interpreter
			if interpreter == "" {
				interpreter, err = pythonbuild.ResolveInterpreter(context.Background(), dev.watch.root, target)
			}
			command.Program = interpreter
			command.Directory, command.Workspace = target.Directory, target.Workspace
			command.Environment = envpolicy.Environ()
			builder := filepath.Join(dev.watch.root, target.Directory, "scenerycontract", "_build.py")
			command.Args = []string{"-B", builder, "--output", "{output}", "--interpreter", interpreter}
		}
		if err != nil {
			return plan, err
		}
		if resolved, ok := lookedUp[command.Program]; ok {
			command.Program = resolved
		} else {
			resolved, err = exec.LookPath(command.Program)
			if err != nil {
				return plan, err
			}
			lookedUp[command.Program] = resolved
			command.Program = resolved
		}
		plan.Commands = append(plan.Commands, command)
	}
	return plan, nil
}

// Refresh is invoked only for declarations and build configuration changes.
func refreshWorkerRebuildPlan(args []string) error {
	if len(args) != 4 && len(args) != 5 {
		return fmt.Errorf("invalid rebuild plan request")
	}
	root, cfg, err := app.DiscoverRoot(args[0])
	if err != nil {
		return err
	}
	var explicit struct {
		JSDependencies []string            `json:"js_dependencies"`
		Commands       map[string][]string `json:"commands"`
	}
	if len(args) == 5 {
		raw, err := os.ReadFile(args[4])
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &explicit); err != nil {
			return err
		}
	}
	ctx := context.Background()
	compiled, err := compiler.CompileContext(ctx, root)
	if err != nil {
		return err
	}
	if compiled.Valid() {
		if compiled.Manifest.ContractRevision != args[1] {
			return fmt.Errorf("application contract changed; restart the application to load its new manifest")
		}
	}
	generated, err := compiler.ManagedGeneratedRoots(compiled)
	if err != nil {
		return err
	}
	scope := &workerInputScope{root: root, generated: generated}
	dev := &workerDevelopment{watch: scope, cfg: cfg}
	bundle, err := dev.prepare(ctx, compiled)
	if err != nil {
		return err
	}
	for i := range dev.js {
		dev.js[i].dependencies = slices.Clone(explicit.Commands[dev.js[i].program.Process])
	}
	hasGo := false
	goWorkerMode := cfg.EffectiveGoWorkerMode("development")
	totalGo := countGoRuntimeServices(compiled.Manifest)
	packableGo := countPackableGoServices(compiled.Manifest)
	resources := cp.ResourcesByAddress(compiled.Manifest)
	goByProcess := map[string]int{}
	for _, service := range bundle.Host.Workers {
		if service.Runtime == "go" {
			hasGo = true
			if idx, exists := goByProcess[service.Process]; exists {
				if len(bundle.Programs[idx].Services) == 0 {
					bundle.Programs[idx].Services = []string{bundle.Programs[idx].Service}
				}
				bundle.Programs[idx].Services = append(bundle.Programs[idx].Services, service.Address)
				bundle.Programs[idx].Databases = mergedServiceSQLDatabases(resources, bundle.Programs[idx].Services)
				continue
			}
			goByProcess[service.Process] = len(bundle.Programs)
		}
		program := workerProgram{Service: service.Address, Process: service.Process, Runtime: service.Runtime}
		if service.Runtime == "go" || service.Runtime == "rust" {
			program.Databases = serviceSQLDatabases(resources, resources[service.Address])
		}
		if service.Runtime == "go" {
			if group := effectiveGoWorkerGroup(resources[service.Address].Spec, goWorkerMode, totalGo, packableGo); group != "" {
				program.Service = "group/" + group
				program.Services = []string{service.Address}
			}
		}
		for _, js := range dev.js {
			if js.program.Service == service.Address {
				program = js.program
				break
			}
		}
		for _, py := range dev.python {
			if py.program.Service == service.Address {
				program = py.program
				break
			}
		}
		bundle.Programs = append(bundle.Programs, program)
	}
	if hasGo {
		dev.goWorkspace, err = build.PrepareForCompileWithContractSnapshotContext(ctx, root, cfg, nil, compiled)
		if err != nil {
			return err
		}
		if err := build.DiscoverDevelopmentWorkerInputs(ctx, dev.goWorkspace); err != nil {
			return err
		}
	}
	if len(dev.rust.services) != 0 {
		dev.rust.inputs, err = rustbuild.DiscoverDevelopmentInputs(ctx, root, dev.rust.services)
		if err != nil {
			return err
		}
	}
	if err := bundle.projectConfig(compiled, nil); err != nil {
		return err
	}
	if err := bundle.resolveDevelopmentConfig(ctx, dev.compiled, cfg, args[2]); err != nil {
		return err
	}
	if len(dev.rust.services) == 0 {
		scope.roots = dev.inputScopeRoots()
	}
	inputs, err := scope.capture()
	if err != nil {
		return err
	}
	if err := scope.addExplicit(inputs, explicit.JSDependencies); err != nil {
		return err
	}
	dev.applied = inputs
	plan, err := dev.project(bundle)
	if err != nil {
		return err
	}
	return writePrivateWorkerJSON(args[3], plan)
}

// checkWorkerPendingMigrations reports pending schema migrations while a live
// worker generation is serving so dev reloads do not publish code against an
// unmigrated schema.
func checkWorkerPendingMigrations(ctx context.Context, root string, cfg app.Config, requirements compiler.SQLRequirements) (returnErr error) {
	if (len(cfg.Database.Migrations) == 0 && !cfg.Database.MigrationsAutoDiscover) || len(requirements) == 0 {
		return nil
	}
	migrations, err := discoverDBMigrationPlans(root, cfg, requirements)
	if err != nil || len(migrations) == 0 {
		return err
	}
	connections := newDBSetupConnections()
	defer func() { returnErr = errors.Join(returnErr, connections.Close()) }()
	results, err := runDBMigrationPlansWithDatabase(
		ctx,
		cfg.AppID(),
		requirements,
		migrations,
		envpolicy.Environ(),
		postgresdb.SchemaMigrationOptions{StatusOnly: true},
		connections,
	)
	if err != nil {
		return err
	}
	for _, result := range results {
		if result.Status != "current" {
			return &pendingMigrationError{Service: result.Service}
		}
	}
	return nil
}

func checkWorkerMigrationsCommand(args []string) error {
	if len(args) != 3 {
		return fmt.Errorf("invalid migration check request")
	}
	root, cfg, err := app.DiscoverRoot(args[0])
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(args[2])
	if err != nil {
		return err
	}
	var requirements compiler.SQLRequirements
	if err := json.Unmarshal(raw, &requirements); err != nil {
		return err
	}
	return checkWorkerPendingMigrations(context.Background(), root, cfg, requirements)
}
