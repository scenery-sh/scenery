package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"scenery.sh/docs"
)

const (
	helpManifestKind = "scenery.help"
)

type helpRootGroup struct {
	Name    string
	Entries []helpRootEntry
}

type helpRootEntry struct {
	Command string
	Summary string
}

type helpReferenceGroup struct {
	Name     string
	Commands []string
}

type helpCommandEntry struct {
	Command              string                    `json:"command"`
	Group                string                    `json:"group"`
	Summary              string                    `json:"summary"`
	Usage                []string                  `json:"usage"`
	Subcommands          []string                  `json:"subcommands,omitempty"`
	Flags                []string                  `json:"flags,omitempty"`
	RequiredCombinations []helpRequiredCombination `json:"required_combinations,omitempty"`
	SideEffectClass      string                    `json:"side_effect_class,omitempty"`
	AppRootRequirement   string                    `json:"app_root_requirement,omitempty"`
	OutputSchemas        []helpOutputSchema        `json:"output_schemas,omitempty"`
	CommonExitCategories []helpExitCategory        `json:"common_exit_categories,omitempty"`
	RelatedCommands      []string                  `json:"related_commands,omitempty"`
	Notes                []string                  `json:"notes,omitempty"`
	JSON                 bool                      `json:"json"`
	Stability            string                    `json:"stability"`
}

type helpRequiredCombination struct {
	When          string   `json:"when"`
	Requires      []string `json:"requires,omitempty"`
	ConflictsWith []string `json:"conflicts_with,omitempty"`
}

type helpOutputSchema struct {
	Mode           string `json:"mode"`
	Kind           string `json:"kind"`
	SchemaRevision string `json:"schema_revision"`
}

type helpExitCategory struct {
	Category       string `json:"category"`
	ExitCode       int    `json:"exit_code"`
	DiagnosticCode string `json:"diagnostic_code,omitempty"`
}

type helpManifest struct {
	cliPayloadIdentity
	Commands []helpCommandEntry `json:"commands"`
}

var rootHelpGroups = []helpRootGroup{
	{Name: "Local dev", Entries: []helpRootEntry{
		{Command: "up", Summary: "Start a local dev runtime"},
		{Command: "ps", Summary: "Show local dev app roots"},
		{Command: "call", Summary: "Invoke the local dev runtime"},
		{Command: "replay", Summary: "Replay an internal failure report or emit a regression test"},
		{Command: "durable", Summary: "Run a durable execution or schedule"},
		{Command: "logs", Summary: "Read, follow, or query dev logs"},
		{Command: "down", Summary: "Stop a local dev runtime"},
		{Command: "prune", Summary: "Remove old stopped dev state"},
	}},
	{Name: "Build and runtime", Entries: []helpRootEntry{
		{Command: "worker", Summary: "Run app workers"},
		{Command: "build", Summary: "Build the deployable bundle"},
		{Command: "check", Summary: "Check the app model and rolling-upgrade safety"},
		{Command: "verify", Summary: "Run automatic contract proofs (rolling-upgrade safety and DB-branch fuzzing)"},
		{Command: "test", Summary: "Run native module tests"},
	}},
	{Name: "App resources", Entries: []helpRootEntry{
		{Command: "inspect", Summary: "Inspect app model and diagnostics as JSON"},
		{Command: "context", Summary: "Describe a module and its contracts"},
		{Command: "assistant", Summary: "Inspect and query application assistants"},
		{Command: "compile", Summary: "Compile the canonical app manifest"},
		{Command: "contract", Summary: "Lift Go types into .scn contract records"},
		{Command: "openapi", Summary: "Export OpenAPI 3.1.1 specs for HTTP gateways"},
		{Command: "schema", Summary: "Read a resource schema"},
		{Command: "fmt", Summary: "Format Scenery source"},
		{Command: "lsp", Summary: "Run the .scn Language Server (stdio)"},
		{Command: "add", Summary: "Scaffold and check an application module"},
		{Command: "generate", Summary: "Generate clients, SQLC, and configured outputs"},
		{Command: "provider", Summary: "Lock declared builtin providers offline"},
		{Command: "db", Summary: "Manage Postgres database lifecycle"},
		{Command: "auth", Summary: "Manage standard-auth superadmin grants"},
		{Command: "task", Summary: "List, inspect, and run app tasks"},
		{Command: "validate", Summary: "Run validation profiles"},
		{Command: "storage", Summary: "Inspect configured storage"},
		{Command: "config", Summary: "Show and change environment configuration"},
		{Command: "snapshot", Summary: "Save and load portable app snapshots"},
		{Command: "harness", Summary: "Run Scenery harnesses"},
	}},
	{Name: "Workspace", Entries: []helpRootEntry{
		{Command: "worktree", Summary: "Create, list, and remove app worktrees"},
		{Command: "feature", Summary: "Track isolated features and validate local main landing"},
		{Command: "framework", Summary: "Select a coherent local Scenery producer"},
	}},
	{Name: "Observability", Entries: []helpRootEntry{
		{Command: "traces", Summary: "List local traces"},
		{Command: "metrics", Summary: "List and query local metrics"},
		{Command: "telemetry", Summary: "Inspect CLI timings and report past runs"},
	}},
	{Name: "System", Entries: []helpRootEntry{
		{Command: "doctor", Summary: "Check host and app readiness"},
		{Command: "version", Summary: "Print version information"},
		{Command: "system", Summary: "Manage agent and toolchain"},
	}},
}

var helpReferenceGroups = []helpReferenceGroup{
	{Name: "App contract", Commands: []string{
		"scenery fmt",
		"scenery context",
		"scenery test",
		"scenery add module",
		"scenery durable run",
		"scenery compile",
		"scenery contract lift",
		"scenery openapi",
		"scenery schema",
	}},
	{Name: "Local dev", Commands: []string{
		"scenery up",
		"scenery call",
		"scenery replay",
		"scenery ps",
		"scenery logs",
		"scenery logs query",
		"scenery down",
		"scenery prune",
	}},
	{Name: "Database", Commands: []string{
		"scenery db list",
		"scenery db query",
		"scenery db shell",
		"scenery db migrate",
		"scenery db seed",
		"scenery db setup",
		"scenery db reset",
		"scenery db drop",
	}},
	{Name: "Workspace", Commands: []string{
		"scenery feature list",
		"scenery feature land",
		"scenery worktree create",
		"scenery worktree list",
		"scenery worktree remove",
		"scenery worktree upgrade",
	}},
	{Name: "Generation", Commands: []string{
		"scenery generate",
		"scenery generate sqlc",
		"scenery generate openapi",
	}},
	{Name: "Tasks", Commands: []string{
		"scenery task list",
		"scenery task inspect",
		"scenery task run",
	}},
	{Name: "Validation", Commands: []string{
		"scenery validate",
		"scenery validate changed",
	}},
	{Name: "Storage", Commands: []string{
		"scenery snapshot save",
		"scenery snapshot verify",
		"scenery snapshot load",
		"scenery inspect storage",
		"scenery storage ls",
		"scenery storage stat",
		"scenery storage put",
		"scenery storage get",
		"scenery storage rm",
		"scenery storage cleanup",
	}},
	{Name: "Runtime", Commands: []string{
		"scenery worker",
		"scenery worker durable",
		"scenery worker durable jobs",
	}},
	{Name: "Build and checks", Commands: []string{
		"scenery build",
		"scenery check",
		"scenery verify",
	}},
	{Name: "Harness", Commands: []string{
		"scenery harness",
	}},
	{Name: "Inspection", Commands: []string{
		"scenery inspect routes",
		"scenery inspect build",
		"scenery inspect storage",
		"scenery inspect harness artifact",
		"scenery inspect harness diagnostics",
		"scenery inspect harness timing",
		"scenery telemetry",
	}},
	{Name: "Assistants", Commands: []string{
		"scenery assistant status",
	}},
	{Name: "Observability", Commands: []string{
		"scenery traces list",
		"scenery metrics",
		"scenery metrics query",
	}},
	{Name: "System", Commands: []string{
		"scenery doctor",
		"scenery version",
		"scenery system agent",
		"scenery system agent restart",
		"scenery system agent install",
		"scenery system toolchain",
	}},
}

var helpCommands = []helpCommandEntry{
	{Command: "fmt", Group: "App contract", Summary: "Format .scn source.", Usage: []string{"scenery fmt [--check] [--app-root <path>] [-o human|json]"}, Flags: []string{"--check", "--app-root <path>", "-o human|json"}, JSON: true, Stability: "stable"},
	{Command: "lsp", Group: "App contract", Summary: "Run the .scn Language Server over stdio (diagnostics, cross-language go-to-definition, hover, completion, formatting).", Usage: []string{"scenery lsp [--app-root <path>]"}, Flags: []string{"--app-root <path>"}, JSON: false, Stability: "experimental"},
	{Command: "compile", Group: "App contract", Summary: "Compile the canonical app manifest.", Usage: []string{"scenery compile [--view source|effective|expanded] [--app-root <path>] [-o human|json]"}, Flags: []string{"--view <view>", "--app-root <path>", "-o human|json"}, JSON: true, Stability: "stable"},
	{Command: "contract", Group: "App contract", Summary: "Contract authoring utilities.", Usage: []string{"scenery contract lift <module-dir> [--type <Name>] [--write] [--app-root <path>] [-o human|json]"}, Subcommands: []string{"lift"}, Flags: []string{"--type <Name>", "--write", "--app-root <path>", "-o human|json"}, JSON: true, Stability: "stable"},
	{Command: "contract lift", Group: "App contract", Summary: "Lift exported Go structs into .scn record definitions.", Usage: []string{"scenery contract lift <module-dir> [--type <Name>] [--write] [--app-root <path>] [-o human|json]"}, Flags: []string{"--type <Name>", "--write", "--app-root <path>", "-o human|json"}, JSON: true, Stability: "stable"},
	{Command: "schema", Group: "App contract", Summary: "Read a resource schema.", Usage: []string{"scenery schema <kind> [-o human|json]"}, Flags: []string{"-o human|json"}, JSON: true, Stability: "stable"},
	{
		Command: "up",
		Group:   "Local dev",
		Summary: "Start a supervised local dev runtime.",
		Usage: []string{
			"scenery up [--env <name>] [--port <n>] [--listen <addr>] [--app-root <path>] [--claim-aliases] [--desktop] [--verbose] [-o human|jsonl]",
			"scenery up --detach [--wait=ready] [--env <name>] [--port <n>] [--listen <addr>] [--app-root <path>] [--claim-aliases] [--desktop] [--verbose] [-o human|json]",
		},
		Flags: []string{"--env <name>", "--port <n>", "--listen <addr>", "--app-root <path>", "--claim-aliases", "--desktop", "--verbose", "-o human|json|jsonl", "--detach", "--wait=ready"},
		RequiredCombinations: []helpRequiredCombination{
			{When: "-o json", Requires: []string{"--detach"}},
			{When: "-o jsonl", ConflictsWith: []string{"--detach"}},
		},
		Notes:     []string{"Foreground `up` streams `-o jsonl` events; `--detach` returns one `-o json` result once the runtime reaches the `--wait` state."},
		JSON:      true,
		Stability: "stable",
	},
	{
		Command: "ps",
		Group:   "Local dev",
		Summary: "Show local dev app roots.",
		Usage:   []string{"scenery ps [-o json] [--app-root <path>] [--watch]", "scenery ps --wait [--timeout <duration>] [--app-root <path>] [-o json]"},
		Flags:   []string{"-o", "json", "--app-root <path>", "--watch", "--wait", "--timeout <duration>"},
		RequiredCombinations: []helpRequiredCombination{
			{When: "--timeout", Requires: []string{"--wait"}},
			{When: "--wait", ConflictsWith: []string{"--watch"}},
		},
		OutputSchemas: []helpOutputSchema{{Mode: "wait", Kind: "scenery.dev-runtime.wait"}},
		Notes:         []string{"Human table output is the default and shows console URLs.", "`-o json` emits the current scenery.agent.status payload for agents and automation.", "`--wait` waits until the app root's source as it is now is served (default 30s, at most 2m) and exits 3 unless the outcome is served."},
		JSON:          true,
		Stability:     "stable",
	},
	{
		Command:     "logs",
		Group:       "Local dev",
		Summary:     "Read, follow, or query dev logs.",
		Usage:       []string{"scenery logs [flags]", "scenery logs query --query <logsql> [flags]"},
		Subcommands: []string{"query"},
		Flags: []string{
			"--app-root <path>", "--since <duration>", "--start <time>", "--end <time>",
			"--limit <n>", "--fields <csv>", "-o", "json", "-o", "jsonl",
			"--stream all|stdout|stderr", "--session <id>", "--source <id>", "--kind <kind>",
			"--level <level>", "--grep <text>", "--follow",
			"--query <logsql>", "--timeout <duration>",
		},
		JSON:      true,
		Stability: "stable",
	},
	{
		Command:   "down",
		Group:     "Local dev",
		Summary:   "Stop a local dev runtime.",
		Usage:     []string{"scenery down [--app-root <path>] [--db] [--state] [--all] [-o json]"},
		Flags:     []string{"--app-root <path>", "--db", "--state", "--all", "-o", "json"},
		JSON:      true,
		Stability: "stable",
	},
	{
		Command: "prune",
		Group:   "Local dev",
		Summary: "Remove old stopped session state and disposable build state.",
		Usage:   []string{"scenery prune --older-than <duration> [--app-root <path>] [--preview] [--db] [--state] [--all] [--build-cache] [-o json]", "scenery prune --orphaned --older-than <duration> [--yes --expect-revision <digest>] [-o json]"},
		Flags:   []string{"--older-than <duration>", "--app-root <path>", "--preview", "--db", "--state", "--all", "--build-cache", "--orphaned", "--yes", "--expect-revision <digest>", "-o", "json"},
		Notes: []string{
			"Default prune removes eligible stale session records only; --state, --db and --all add disposable session files and the selected worktree's whole managed database cluster.",
			"--build-cache removes development-cache workspaces whose recorded app root no longer exists or whose build state is older than --older-than, keeps locked workspaces and those of running runtimes, and with --app-root also removes that root's framework snapshots and producers that neither .scenery/build/framework.json nor .scenery/build/runtime-framework.json selects.",
			"--orphaned previews the retained state of checkouts that no longer exist: each state directory and the managed database container and volume it names. --yes with the previewed --expect-revision deletes exactly that selection, application data included.",
		},
		JSON:      true,
		Stability: "stable",
	},
	{
		Command: "db",
		Group:   "Database",
		Summary: "Manage Postgres database lifecycle, server status, and local shells.",
		Usage: []string{
			"scenery db list|shell [--app-root <path>] [service]",
			"scenery db query --service <module> <sql> [--param <value> ...] [--limit <n>] [--timeout <duration>] [--app-root <path>] [-o human|json]",
			"scenery db seed|setup|reset|drop [--app-root <path>] [-o json]",
			"scenery db migrate [service] [--status | --adopt-initial] [--app-root <path>] [-o json]",
			"scenery db seed [--env <name>] [--app-root <path>] [-o json]",
			"scenery db server status|start|stop|logs [--app-root <path>] [-o json]",
		},
		Subcommands: []string{"list", "shell", "query", "migrate", "seed", "setup", "reset", "drop", "server"},
		Flags:       []string{"--app-root <path>", "-o", "json", "--dry-run", "--yes", "--status", "--adopt-initial", "--env <name>"},
		JSON:        true,
		Stability:   "stable",
	},
	{
		Command: "db query", Group: "Database", Summary: "Run one PostgreSQL statement in the selected service schema.",
		Usage:           []string{"scenery db query --service <module> <sql> [--param <value> ...] [--limit <n>] [--timeout <duration>] [--app-root <path>] [-o human|json]"},
		Flags:           []string{"--service <module>", "--sql <sql>", "--param <value>", "--limit <n>", "--timeout <duration>", "--app-root <path>", "-o human|json"},
		Notes:           []string{"Supply SQL positionally or with --sql. Repeat --param for $1, $2, and subsequent placeholders. The default result cap is 200 rows.", "The statement runs for at most --timeout (default 30s, at most 1h) and waits at most 5s for a lock."},
		SideEffectClass: "mixed", AppRootRequirement: "required",
		OutputSchemas: []helpOutputSchema{{Mode: "query", Kind: dbQueryKind}}, JSON: true, Stability: "beta",
	},
	{
		Command: "durable", Group: "Local dev", Summary: "Run a declared durable execution or schedule.",
		Usage:       []string{"scenery durable run <target> [--input <json>] [--wait=true|false] [--timeout <duration>] [--app-root <path>] [-o human|json]"},
		Subcommands: []string{"run"}, JSON: true, Stability: "beta",
	},
	{
		Command: "durable run", Group: "Local dev", Summary: "Trigger a declared durable execution or schedule in the running worker Host.",
		Usage:           []string{"scenery durable run <target> [--input <json>] [--wait=true|false] [--timeout <duration>] [--app-root <path>] [-o human|json]"},
		Flags:           []string{"--input <json>", "--wait[=true|false]", "--timeout <duration>", "--app-root <path>", "-o human|json"},
		Notes:           []string{"Waits up to 30s by default. --wait=false returns the job ID after dispatch. A schedule uses its declared input unless --input is provided."},
		SideEffectClass: "local_runtime", AppRootRequirement: "required",
		OutputSchemas: []helpOutputSchema{{Mode: "run", Kind: durableRunKind}}, JSON: true, Stability: "beta",
	},
	{
		Command: "add", Group: "App contract", Summary: "Add an application module.",
		Usage:       []string{"scenery add module <name> --runtime go|rust|ts|js|python [--app-root <path>] [-o human|json]"},
		Subcommands: []string{"module"}, JSON: true, Stability: "beta",
	},
	{
		Command: "add module", Group: "App contract", Summary: "Scaffold a module, generate its contracts, and check the application.",
		Usage:           []string{"scenery add module <name> --runtime go|rust|ts|js|python [--app-root <path>] [-o human|json]"},
		Flags:           []string{"--runtime go|rust|ts|js|python", "--app-root <path>", "-o human|json"},
		SideEffectClass: "workspace_mutation", AppRootRequirement: "required",
		OutputSchemas: []helpOutputSchema{{Mode: "module", Kind: addModuleKind}}, JSON: true, Stability: "beta",
	},
	{
		Command:     "worktree",
		Group:       "Workspace",
		Summary:     "Manage app worktrees, give a linked checkout its declared Git-ignored inputs and explicitly upgrade retained metadata.",
		Usage:       []string{"scenery worktree create <name> [--from <branch>] [--preset <name>] [--prepare-db] [--app-root <path>] [-o json]", "scenery worktree list [--app-root <path>] [-o json]", "scenery worktree remove <name> [--app-root <path>] [-o json]", "scenery worktree upgrade [--app-root <path>] [--yes --expect-revision <digest>] [-o json]"},
		Subcommands: []string{"create", "list", "remove", "upgrade"},
		Flags:       []string{"--from <branch>", "--preset <name>", "--prepare-db", "--app-root <path>", "--yes", "--expect-revision <digest>", "-o", "json"},
		JSON:        true,
		Stability:   "stable",
	},
	{
		Command:     "feature",
		Group:       "Workspace",
		Summary:     "Track local feature checkpoints and publish validated integration candidates to main.",
		Subcommands: featureActions[:],
		Usage: []string{
			"scenery feature create <name> --purpose <text> [--path <path>] [--depends-on <name>...] [--repo-root <path>] [-o human|json]",
			"scenery feature register <name> --purpose <text> --path <path> [--depends-on <name>...] [--repo-root <path>] [-o human|json]",
			"scenery feature list [--repo-root <path>] [-o human|json]",
			"scenery feature list --watch [--interval <duration>] [--repo-root <path>] [-o human|jsonl]",
			"scenery feature check <name> [--repo-root <path>] [-o human|json]",
			"scenery feature check --candidate <id> --expect-revision <digest> [--repo-root <path>] [-o human|json]",
			"scenery feature land <name>... [--commit <commit>] [--repo-root <path>] [-o human|json]",
			"scenery feature land --candidate <id> [--yes --expect-revision <digest>] [--repo-root <path>] [-o human|json]",
			"scenery feature close <name> [--repo-root <path>] [-o human|json]",
		},
		Flags:     []string{"--repo-root <path>", "--path <path>", "--purpose <text>", "--depends-on <name>", "--candidate <id>", "--commit <commit>", "--yes", "--expect-revision <digest>", "--watch", "--interval <duration>", "-o human|json|jsonl"},
		JSON:      true,
		Stability: "stable",
		Notes:     []string{"Works in Git repositories without .scenery.json. Reads scenery.features.json for focused and required landing checks. Only origin/main is pushed. Use feature land --candidate <id> to refresh the review after resolving conflicts."},
	},
	{
		Command: "framework",
		Group:   "Workspace",
		Summary: "Prepare, link, unlink, inspect, or generate a thin wrapper for a coherent Scenery producer.",
		Usage: []string{
			"scenery framework use [--source <checkout>] [--app-root <path>] [-o human|json]",
			"scenery framework link <checkout> [--app-root <path>] [-o human|json]",
			"scenery framework unlink [--app-root <path>] [-o human|json]",
			"scenery framework inspect [--runtime] [--app-root <path>] [-o human|json]",
			"scenery framework wrapper [--output <path>] [--check] [--app-root <path>] [-o human|json]",
		},
		Subcommands: []string{"use", "link", "unlink", "inspect", "wrapper"},
		Flags:       []string{"--source <checkout>", "--runtime", "--output <path>", "--check", "--app-root <path>", "-o human|json"},
		JSON:        true,
		Stability:   "stable",
		Notes:       []string{"`scenery framework link <checkout>` binds a local Scenery checkout under .scenery/framework/link.json without editing go.mod; `scenery up` watches the linked checkout and hands off automatically when its sources change.", "`scenery framework wrapper` generates or verifies a zero-dependency POSIX-sh scripts/scenery thin wrapper supporting prebuilt framework_version releases, local links, and pinned go.mod modules."},
	},
	{
		Command:     "provider",
		Group:       "Generation",
		Summary:     "Explicitly refresh declared builtin provider locks from this binary, without downloads.",
		Usage:       []string{"scenery provider lock [--check] [--app-root <path>] [-o human|json]"},
		Subcommands: []string{"lock"},
		Flags:       []string{"--check", "--app-root <path>", "-o human|json"},
		JSON:        true,
		Stability:   "stable",
	},
	{
		Command:       "openapi",
		Group:         "App resources",
		Summary:       "Export brand-neutral OpenAPI 3.1.1 documents for HTTP gateways.",
		Usage:         []string{"scenery openapi [--gateway <name>] [--format json|yaml] [--output <path>] [--include-framework] [--app-root <path>] [-o human|json]"},
		Flags:         []string{"--gateway <name>", "--format json|yaml", "--output <path>", "--include-framework", "--app-root <path>", "-o human|json"},
		OutputSchemas: []helpOutputSchema{{Mode: "export", Kind: "scenery.openapi.export"}},
		Notes: []string{
			"Writes raw OpenAPI 3.1.1 JSON or YAML to stdout when --output is omitted in human mode.",
			"Use `scenery generate openapi --output <path> --check` to verify committed OpenAPI files stay in sync.",
		},
		JSON:      true,
		Stability: "stable",
	},
	{
		Command:       "generate",
		Group:         "Generation",
		Summary:       "Generate native contracts, TypeScript targets, OpenAPI specs, SQLC, and configured outputs.",
		Usage:         []string{"scenery generate [--target contracts|typescript_client.<name>] [--check] [--app-root <path>] [-o human|json]", "scenery generate sqlc [--app-root <path>] [--dry-run] [-o json]", "scenery generate openapi --output <path> [--gateway <name>] [--format json|yaml] [--check] [--include-framework] [--app-root <path>] [-o human|json]"},
		Subcommands:   []string{"sqlc", "openapi"},
		Flags:         []string{"--target <target>", "--check", "--non-interactive", "--quiet", "--app-root <path>", "--dry-run", "--gateway <name>", "--format json|yaml", "--output <path>", "--include-framework", "-o human|json"},
		OutputSchemas: []helpOutputSchema{{Mode: "sqlc plan", Kind: "scenery.generate.plan"}, {Mode: "openapi export", Kind: "scenery.openapi.export"}},
		JSON:          true,
		Stability:     "stable",
	},
	{
		Command:     "task",
		Group:       "Tasks",
		Summary:     "List, inspect, and run app tasks.",
		Usage:       []string{"scenery task list [--app-root <path>] [-o json]", "scenery task inspect <target> [--app-root <path>] [--lang go|typescript] [-o json]", "scenery task run <target> [--app-root <path>] [--env <name>] [--lang go|typescript] [-- script args...]"},
		Subcommands: []string{"list", "inspect", "run"},
		Flags:       []string{"--app-root <path>", "--env <name>", "--lang go|typescript", "-o", "json"},
		JSON:        true,
		Stability:   "stable",
	},
	{
		Command: "storage",
		Group:   "App resources",
		Summary: "Operate on worktree-isolated storage; discover with inspect storage.",
		Usage: []string{
			"scenery storage ls <store> [--tenant <tenant>] [--prefix <prefix>] [--delimiter /] [--cursor <cursor>] [--limit <n>] -o json [--app-root <path>]",
			"scenery storage stat <store> <key> [--tenant <tenant>] -o json [--app-root <path>]",
			"scenery storage put <store> <key> <file|-> [--tenant <tenant>] [--content-type <type>] [--metadata <json-file>] [--if-absent | --if-match <etag>] -o json [--app-root <path>]",
			"scenery storage get <store> <key> [--tenant <tenant>] --output <file> -o json [--app-root <path>]",
			"scenery storage rm <store> <key> [--tenant <tenant>] [--if-match <etag>] -o json [--app-root <path>]",
			"scenery storage rm <store> <prefix> [--tenant <tenant>] --recursive [--dry-run | --yes --expect-revision <digest>] -o json [--app-root <path>]",
			"scenery storage cleanup [--purge] [--dry-run | --yes --expect-revision <digest>] -o json [--app-root <path>]",
		},
		Subcommands: []string{"ls", "stat", "put", "get", "rm", "cleanup"},
		Flags:       []string{"-o", "json", "--app-root <path>", "--tenant <tenant>", "--prefix <prefix>", "--delimiter /", "--cursor <cursor>", "--limit <n>", "--output <file>", "--content-type <type>", "--metadata <json-file>", "--if-absent", "--if-match <etag>", "--recursive", "--dry-run", "--purge", "--yes", "--expect-revision <digest>"},
		JSON:        true,
		Stability:   "beta",
	},
	{
		Command:     "snapshot",
		Group:       "Storage",
		Summary:     "Save, verify, and load portable Postgres and storage snapshots.",
		Usage:       []string{"scenery snapshot save --output <file.zip> [--db] [--storage] [--app-root <path>] [-o json]", "scenery snapshot verify --input <file.zip> [--expect-sha256 <digest>] [-o json]", "scenery snapshot load --input <file.zip> [--expect-sha256 <digest>] [--db] [--storage] --mode overwrite|merge [--on-conflict fail|skip|overwrite] [--yes] [--dry-run] [--app-root <path>] [-o json]"},
		Subcommands: []string{"save", "verify", "load"},
		Flags:       []string{"--output <file.zip>", "--input <file.zip>", "--db", "--storage", "--mode overwrite|merge", "--on-conflict fail|skip|overwrite", "--yes", "--dry-run", "--expect-sha256 <digest>", "--app-root <path>", "-o", "json"},
		JSON:        true,
		Stability:   "beta",
	},
	{
		Command:     "auth",
		Group:       "App resources",
		Summary:     "Manage standard-auth superadmin grants in local or production Postgres.",
		Usage:       []string{"scenery auth superadmin grant|revoke <email> [--reason <text>] [--app-root <path>] [--database-url <url>] [-o human|json]", "scenery auth superadmin list [--app-root <path>] [--database-url <url>] [-o human|json]"},
		Subcommands: []string{"superadmin"},
		Flags:       []string{"--reason <text>", "--app-root <path>", "--database-url <url>", "-o human|json"},
		OutputSchemas: []helpOutputSchema{
			{Mode: "default", Kind: authSuperadminKind},
		},
		SideEffectClass:    "mixed",
		AppRootRequirement: "optional",
		JSON:               true,
		Stability:          "beta",
	},
	{
		Command:     "validate",
		Group:       "Validation",
		Summary:     "Run app-owned validation profiles.",
		Usage:       []string{"scenery validate [<profile>] [--app-root <path>] [-o json] [--write] [--dry-run]", "scenery validate changed [--base <ref>] [--app-root <path>] [-o json] [--write] [--dry-run]"},
		Subcommands: []string{"changed"},
		Flags:       []string{"--app-root <path>", "--base <ref>", "-o", "json", "--write", "--dry-run"},
		JSON:        true,
		Stability:   "stable",
	},
	{
		Command: "worker",
		Group:   "Runtime",
		Summary: "Run workers.",
		Usage: []string{
			"scenery worker [--app-root <path>] [--env <name>] [--log-format text|json]",
			"scenery worker durable jobs list|inspect|cancel|retry [job-id] --service <name> [--app-root <path>] -o json",
		},
		Subcommands: []string{"durable"},
		Flags:       []string{"--app-root <path>", "--env <name>", "--log-format text|json", "-o", "json"},
		JSON:        true,
		Stability:   "beta",
	},
	{
		Command: "build",
		Group:   "Build and checks",
		Summary: "Build the deployable application bundle, its Linux container image, or a configured desktop shell.",
		Usage: []string{
			"scenery build [--development] [--target <go-target>] [--app-root <path>] [--output <dir>] [-o human|json]",
			"scenery build --oci <image> [--platform linux/amd64|linux/arm64] [--oci-context <dir>] [--target <go-target>] [--app-root <path>] [-o human|json]",
			"scenery build --desktop [--env <name>] [--app-root <path>] [-o human|json]",
		},
		Flags: []string{
			"--development",
			"--target <go-target>",
			"--output <dir>",
			"--oci <image>",
			"--platform linux/amd64|linux/arm64",
			"--oci-context <dir>",
			"--desktop",
			"--env <name>",
			"--app-root <path>",
			"-o human|json",
		},
		RequiredCombinations: []helpRequiredCombination{
			{When: "--env", Requires: []string{"--desktop"}},
			{When: "--development", ConflictsWith: []string{"--desktop"}},
			{When: "--desktop", ConflictsWith: []string{"--target", "--output", "--development"}},
			{When: "--platform", Requires: []string{"--oci"}},
			{When: "--oci-context", Requires: []string{"--oci"}},
			{When: "--oci", ConflictsWith: []string{"--desktop", "--output", "--development"}},
		},
		SideEffectClass:    "local_artifacts",
		AppRootRequirement: "required",
		OutputSchemas: []helpOutputSchema{
			{Mode: "application", Kind: "scenery.build.result"},
			{Mode: "oci", Kind: "scenery.build.result"},
			{Mode: "desktop", Kind: "scenery.build.desktop"},
		},
		CommonExitCategories: []helpExitCategory{
			{Category: "success", ExitCode: 0},
			{Category: "invalid_request", ExitCode: 2, DiagnosticCode: "SCN8001"},
			{Category: "failed_precondition", ExitCode: 3, DiagnosticCode: "SCN8003"},
			{Category: "internal", ExitCode: 10, DiagnosticCode: "SCN9000"},
		},
		RelatedCommands: []string{
			"scenery inspect build -o json",
			"scenery check -o json",
			"scenery generate --check -o json",
		},
		JSON:      true,
		Stability: "stable",
	},
	{
		Command: "call", Group: "Local dev", Summary: "Call a binding in the local development runtime and include its trace.",
		Usage:                []string{"scenery call <target> [--input <json>|--input-file <path>] [--as <principal>] [--tenant <id>] [--wait] [--app-root <path>] [-o human|json]"},
		Flags:                []string{"--input <json>", "--input-file <path>", "--as <principal>", "--tenant <id>", "--wait", "--app-root <path>", "-o human|json"},
		Notes:                []string{"Compilation failures for the current source are returned before dispatch.", "Use a quoted method and concrete path for an HTTP route with parameters.", "--as and --tenant use the app's local development authentication bootstrap."},
		RequiredCombinations: []helpRequiredCombination{{When: "--input", ConflictsWith: []string{"--input-file"}}},
		AppRootRequirement:   "required", SideEffectClass: "local_runtime",
		OutputSchemas: []helpOutputSchema{{Mode: "invoke", Kind: "scenery.call.result"}}, JSON: true, Stability: "beta",
	},
	{
		Command: "replay", Group: "Local dev", Summary: "Deterministically replay a runtime failure report or production flight record, or emit a runnable regression test.",
		Usage: []string{
			"scenery replay <report-token> [--wait] [--app-root <path>] [-o human|json]",
			"scenery replay <report-token> --emit-test [--output <path>] [--app-root <path>] [-o human|json]",
			"scenery replay prod://[host/]<report-token> [--from <url-or-path>] [--emit-test] [--output <path>] [--app-root <path>] [-o human|json]",
		},
		Flags:                []string{"--from <url-or-path>", "--emit-test", "--output <path>", "--wait", "--app-root <path>", "-o human|json"},
		Notes:                []string{"Use prod://<report-token> with --from <url-or-path> (or SCENERY_PROD_URL + SCENERY_OPERATOR_TOKEN) to fetch a redacted production flight record and seed offline egress VCR cassettes."},
		RequiredCombinations: []helpRequiredCombination{{When: "--output", Requires: []string{"--emit-test"}}},
		AppRootRequirement:   "required", SideEffectClass: "mixed",
		OutputSchemas: []helpOutputSchema{{Mode: "replay", Kind: replayResultKind}}, JSON: true, Stability: "beta",
	},
	{
		Command: "context", Group: "App resources", Summary: "Read static module context, handler signatures, effective operations, and blast radius.",
		Usage:              []string{"scenery context --for <module|service|operation|type|event|route|file[:line]> [--app-root <path>] [-o human|json]"},
		Flags:              []string{"--for <module|service|operation|type|event|route|file[:line]>", "--app-root <path>", "-o human|json"},
		AppRootRequirement: "required", SideEffectClass: "read_only",
		OutputSchemas: []helpOutputSchema{{Mode: "inspect", Kind: "scenery.context"}},
		Notes: []string{
			"Use --for with a module, service, operation, record/enum/union type, event, HTTP route, or file[:line] without reading generated scenerycontract/ files.",
			"Returns exact file:line locations, target handler signatures, resolved contract_types, effective operation specs (after http_defaults, shorthands, and auto_bind), and cross-module + frontend used_by blast radius.",
		},
		JSON: true, Stability: "beta",
	},
	{
		Command: "test", Group: "Build and checks", Summary: "Refresh application contracts and run native module tests.",
		Usage: []string{
			"scenery test [<module|directory>...] [--with-host] [--branch-db] [--app-root <path>] [-o human|json]",
			"scenery test --changed [--changed-base <ref>] [--with-host] [--branch-db] [--app-root <path>] [-o human|json]",
		},
		Flags: []string{"--changed", "--changed-base <ref>", "--with-host", "--branch-db", "--app-root <path>", "-o human|json"},
		RequiredCombinations: []helpRequiredCombination{
			{When: "--changed-base", Requires: []string{"--changed"}},
		},
		AppRootRequirement: "required", SideEffectClass: "local_artifacts",
		OutputSchemas: []helpOutputSchema{{Mode: "tests", Kind: "scenery.test.result"}}, JSON: true, Stability: "beta",
	},
	{
		Command: "check",
		Group:   "Build and checks",
		Summary: "Check the app model and optional rolling-upgrade compatibility.",
		Usage: []string{
			"scenery check [--app-root <path>] [-o json]",
			"scenery check --against <ref> [--app-root <path>] [-o human|json]",
		},
		Flags:     []string{"--against <ref>", "--app-root <path>", "-o human|json"},
		Notes:     []string{"With -o json, handler and contract diagnostics include exact file:line locations, expected signatures, resolved contract_types, and used_by blast radius."},
		JSON:      true,
		Stability: "stable",
	},
	{
		Command: "verify",
		Group:   "Build and checks",
		Summary: "Prove rolling-upgrade safety and fuzz auth/idempotency invariants over isolated DB branches.",
		Usage: []string{
			"scenery verify [--against <ref>] [--fuzz] [--concurrency <n>] [--app-root <path>] [--quiet] [-o human|json]",
		},
		Flags:              []string{"--against <ref>", "--fuzz", "--concurrency <n>", "--app-root <path>", "--quiet", "-o human|json"},
		AppRootRequirement: "required",
		SideEffectClass:    "local_artifacts",
		OutputSchemas:      []helpOutputSchema{{Mode: "verify", Kind: verifyResultPayloadKind}},
		JSON:               true,
		Stability:          "beta",
	},
	{
		Command:   "harness",
		Group:     "Harness",
		Summary:   "Run the application harness.",
		Usage:     []string{"scenery harness [--app-root <path>] [-o json] [--write] [--with-validation[=<profile>]]"},
		Flags:     []string{"--app-root <path>", "-o", "json", "--write", "--with-validation[=<profile>]"},
		JSON:      true,
		Stability: "stable",
	},
	{
		Command: "inspect",
		Group:   "Inspection",
		Summary: "Inspect app models, UI adherence, and diagnostics.",
		Usage: []string{
			"scenery inspect storage [--stats] -o json [--app-root <path>]",
			"scenery inspect build -o json [--app-root <path>]",
			"scenery inspect ui [--frontend <name>] [--app-root <path>] [-o human|json]",
			"scenery inspect harness [artifact <name>|diagnostics --severity error|warning|timing --top <n>] -o json [--app-root <path>] [--repo-root <path>]",
			"scenery inspect report <report-token> -o json",
		},
		Subcommands:   []string{"routes", "build", "storage", "ui", "harness", "report"},
		Flags:         []string{"-o", "human|json", "--app-root <path>", "--frontend <name>", "--repo-root <path>", "--stats", "--session <id>", "--severity error|warning", "--top <n>"},
		OutputSchemas: []helpOutputSchema{{Mode: "report", Kind: "scenery.failure.report"}},
		JSON:          true,
		Stability:     "stable",
	},
	{
		Command:       "assistant",
		Group:         "Assistants",
		Summary:       "Query application assistants.",
		Usage:         []string{"scenery assistant status <name> -o json [--app-root <path>]"},
		Subcommands:   []string{"status"},
		Flags:         []string{"--app-root <path>", "-o", "json"},
		OutputSchemas: []helpOutputSchema{{Mode: "status", Kind: "scenery.assistant.status"}},
		JSON:          true,
		Stability:     "stable",
	},
	{
		Command:       "assistant status",
		Group:         "Assistants",
		Summary:       "Read one assistant's provider-neutral runtime status.",
		Usage:         []string{"scenery assistant status <name> -o json [--app-root <path>]"},
		Flags:         []string{"--app-root <path>", "-o", "json"},
		OutputSchemas: []helpOutputSchema{{Mode: "status", Kind: "scenery.assistant.status"}},
		JSON:          true,
		Stability:     "stable",
	},
	{
		Command:     "inspect harness",
		Group:       "Inspection",
		Summary:     "Inspect harness artifacts, diagnostics, and timings.",
		Usage:       []string{"scenery inspect harness [artifact <name>|diagnostics --severity error|warning|timing --top <n>] -o json [--app-root <path>] [--repo-root <path>]"},
		Subcommands: []string{"artifact", "diagnostics", "timing"},
		Flags:       []string{"-o", "json", "--app-root <path>", "--repo-root <path>", "--severity error|warning", "--top <n>"},
		JSON:        true,
		Stability:   "stable",
	},
	{
		Command:     "traces",
		Group:       "Observability",
		Summary:     "List local traces.",
		Usage:       []string{"scenery traces list [-o json] [--app-root <path>] [--session <id>] [--service <name>] [--endpoint <name>] [--trace-id <id>] [--status ok|error] [--min-duration-ms <n>] [--since <duration>] [--limit <n>] [--slowest]"},
		Subcommands: []string{"list"},
		Flags:       []string{"-o", "json", "--app-root <path>", "--session <id>", "--service <name>", "--endpoint <name>", "--trace-id <id>", "--status ok|error", "--min-duration-ms <n>", "--since <duration>", "--limit <n>", "--slowest"},
		JSON:        true,
		Stability:   "stable",
	},
	{
		Command:     "metrics",
		Group:       "Observability",
		Summary:     "List and query local metrics.",
		Usage:       []string{"scenery metrics [-o json] [--app-root <path>] [--session <id>] [--service <name>] [--endpoint <name>] [--trace-id <id>] [--status ok|error] [--min-duration-ms <n>] [--slowest] [--since <duration>] [--limit <n>]", "scenery metrics query [-o json] [--app-root <path>] --promql <query> [--instant] [--since <duration>] [--start <time>] [--end <time>] [--step <duration>] [--timeout <duration>] [--limit <n>]"},
		Subcommands: []string{"query"},
		Flags:       []string{"-o", "json", "--app-root <path>", "--promql <query>", "--instant", "--session <id>", "--service <name>", "--endpoint <name>", "--trace-id <id>", "--status ok|error", "--min-duration-ms <n>", "--slowest", "--since <duration>", "--start <time>", "--end <time>", "--step <duration>", "--timeout <duration>", "--limit <n>"},
		JSON:        true,
		Stability:   "stable",
	},
	{
		Command:       "telemetry",
		Group:         "Observability",
		Summary:       "Inspect CLI timings, rebuilds, and worker faults.",
		Usage:         []string{"scenery telemetry [--app <id-or-name>]... [--command <command-key>]... [--measurement completion|startup]... [--since <duration>] [--limit <n>] [-o human|json]", "scenery telemetry report [--app <id-or-name>]... [--since <duration>] [-o human|json]"},
		Subcommands:   []string{"report"},
		Flags:         []string{"--app <id-or-name>", "--command <command-key>", "--measurement completion|startup", "--since <duration>", "--limit <n>", "-o human|json"},
		Notes:         []string{"report reconstructs past runs from the CLI records and the event logs of detached scenery up supervisors; it reports aggregates, daily/producer trends, faults, and findings, never command text or file contents, and reads the last 30 days unless --since says otherwise.", "Repeat --app, --command, or --measurement to match any requested value.", "scenery up records startup immediately when its new owner reaches readiness; it does not record supervisor lifetime or already-running acquisition as startup.", "p50/p95 use up to 10,000 successful latency samples and exclude long-running completions.", "Rebuild timing starts when the change is observed. The Go link stage includes compilation performed by its single build invocation.", "Telemetry records configured app identity. It omits filesystem paths and raw arguments.", "Historical records without app identity remain visible as unattributed unless an app filter is selected. Bare historical command keys have no recorded subcommand."},
		OutputSchemas: []helpOutputSchema{{Mode: "query", Kind: cliTelemetryPayloadKind}, {Mode: "report", Kind: telemetryReportPayloadKind}},
		JSON:          true,
		Stability:     "stable",
	},
	{
		Command:   "doctor",
		Group:     "System",
		Summary:   "Check host and app readiness.",
		Usage:     []string{"scenery doctor [--app-root <path>] [-o json]"},
		Flags:     []string{"--app-root <path>", "-o", "json"},
		JSON:      true,
		Stability: "stable",
	},
	{
		Command:     "config",
		Group:       "App resources",
		Summary:     "Show and change typed environment configuration.",
		Usage:       []string{"scenery config show [KEY] [--env <name>] [--app-root <path>] [-o json]", "scenery config set KEY [VALUE] --env <name> [--stdin | --null] [--expect-revision <revision>] [--app-root <path>] [-o json]", "scenery config unset KEY --env <name> [--expect-revision <revision>] [--app-root <path>] [-o json]"},
		Subcommands: []string{"show", "set", "unset"},
		Flags:       []string{"--env <name>", "--stdin", "--null", "--expect-revision <revision>", "--app-root <path>", "-o", "json"},
		Notes:       []string{"Configuration is selected by application and environment only: every local worktree of the application shares an environment's values.", "Keys are deployment-phase package inputs such as designs.weather_pack_root and framework inputs such as auth.google_client_secret; `show` lists the catalog.", "Secrets are never arguments: `set` of a secret reads a hidden prompt or exact --stdin bytes and `show` reports only whether it is configured.", "Local runtimes apply a new revision by restarting only consuming services."},
		JSON:        true,
		Stability:   "beta",
	},
	{
		Command:   "version",
		Group:     "System",
		Summary:   "Print version information.",
		Usage:     []string{"scenery version [-o json]"},
		Flags:     []string{"-o", "json"},
		JSON:      true,
		Stability: "stable",
	},
	{
		Command:     "system",
		Group:       "System",
		Summary:     "Manage agent and toolchain.",
		Usage:       []string{"scenery system agent [--socket <path>] [--router-listen <addr>] [--router-http] [--supervised] [-o json]", "scenery system agent restart [--socket <path>] [--router-listen <addr>] [--router-http] [-o json]", "scenery system agent install|uninstall [-o json]", "scenery system toolchain list|sync|verify [-o json] [--tool <name>] [--all] [--include-source-locks] [--platform <os/arch>]", "scenery system toolchain path [-o json] --tool <name>"},
		Subcommands: []string{"agent", "toolchain"},
		Flags:       []string{"--socket <path>", "--router-listen <addr>", "--router-http", "--supervised", "-o", "json", "--tool <name>", "--all", "--include-source-locks", "--platform <os/arch>"},
		JSON:        true,
		Stability:   "stable",
	},
}

func helpCommand(args []string) error {
	return writeHelp(os.Stdout, args)
}

func writeHelp(w io.Writer, args []string) error {
	topics, jsonOutput, agentGuide, err := parseHelpCommandArgs(withoutHelpFlags(args))
	if err != nil {
		return err
	}
	if agentGuide {
		if jsonOutput {
			return writeCLIJSON(w, map[string]any{
				"format": "markdown",
				"source": "docs/agent-guide.md",
				"guide":  docs.AgentGuide,
			})
		}
		_, err := io.WriteString(w, docs.AgentGuide)
		return err
	}
	if len(topics) == 0 {
		if jsonOutput {
			return writeHelpJSON(w)
		}
		writeRootHelp(w)
		return nil
	}
	if len(topics) == 1 && topics[0] == "all" {
		if jsonOutput {
			return writeHelpJSON(w)
		}
		writeHelpAll(w)
		return nil
	}
	entry, ok := findHelpCommand(topics)
	if !ok {
		return fmt.Errorf("invalid_request: unknown help topic %q; %s", strings.Join(topics, " "), unknownWordHint(topics[0], builtinCommandNames(), "scenery help"))
	}
	if jsonOutput {
		return writeScopedHelpJSON(w, entry)
	}
	writeCommandHelp(w, entry)
	return nil
}

func parseHelpCommandArgs(args []string) ([]string, bool, bool, error) {
	jsonOutput := false
	agentGuide := false
	flags := newCLIFlagSet("help")
	registerJSONOutput(flags, &jsonOutput)
	flags.BoolVar(&agentGuide, "agent", false, "")
	topics, err := parseCLIFlags(flags, args)
	if err != nil {
		return nil, false, false, fmt.Errorf("invalid_request: %w", err)
	}
	if agentGuide && len(topics) > 0 {
		return nil, false, false, usageErrorf("help --agent does not accept a topic")
	}
	return topics, jsonOutput, agentGuide, nil
}

func helpCommandDescriptor(entry helpCommandEntry) helpCommandEntry {
	entry.OutputSchemas = append([]helpOutputSchema(nil), entry.OutputSchemas...)
	for index := range entry.OutputSchemas {
		identity := newCLIPayloadIdentity(entry.OutputSchemas[index].Kind)
		entry.OutputSchemas[index].SchemaRevision = identity.SchemaRevision
	}
	return entry
}

func helpCommandDescriptors(entries []helpCommandEntry) []helpCommandEntry {
	descriptors := make([]helpCommandEntry, 0, len(entries))
	for _, entry := range entries {
		descriptors = append(descriptors, helpCommandDescriptor(entry))
	}
	return descriptors
}

func writeScopedHelpJSON(w io.Writer, entry helpCommandEntry) error {
	manifest := helpManifest{
		cliPayloadIdentity: newCLIPayloadIdentity(helpManifestKind),
		Commands:           []helpCommandEntry{helpCommandDescriptor(entry)},
	}
	return writeCLIJSON(w, manifest)
}

func helpEntryAcceptsTail(entry helpCommandEntry, topic string) bool {
	if topic == entry.Command {
		return true
	}
	tail := strings.TrimSpace(strings.TrimPrefix(topic, entry.Command))
	if tail == topic || tail == "" {
		return false
	}
	subcommand, _, _ := strings.Cut(tail, " ")
	for _, candidate := range entry.Subcommands {
		if candidate == subcommand {
			return true
		}
	}
	return false
}

func findHelpCommand(parts []string) (helpCommandEntry, bool) {
	topic := strings.TrimSpace(strings.Join(parts, " "))
	var selected helpCommandEntry
	found := false
	for _, entry := range helpCommands {
		if helpEntryAcceptsTail(entry, topic) && (!found || len(entry.Command) > len(selected.Command)) {
			selected = entry
			found = true
		}
	}
	return selected, found
}

func writeRootHelp(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Scenery - build, run, and inspect app services.")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintln(w, "  scenery <command> [args] [flags]")
	_, _ = fmt.Fprintln(w, "  scenery help <command> [-o human|json]")
	_, _ = fmt.Fprintln(w, "  scenery <command> -h|--help")
	_, _ = fmt.Fprintln(w, "  scenery help all")
	_, _ = fmt.Fprintln(w, "  scenery help --agent [-o json]")
	_, _ = fmt.Fprintln(w, "  scenery help -o json")
	for _, group := range rootHelpGroups {
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintf(w, "%s:\n", group.Name)
		for _, entry := range group.Entries {
			_, _ = fmt.Fprintf(w, "  %-10s %s\n", entry.Command, entry.Summary)
		}
	}
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, `Use "scenery help <command>" for flags and subcommands.`)
	_, _ = fmt.Fprintln(w, `Use "scenery help --agent" for the concise AI-agent guide (.scn conventions & CLI/MCP workflow).`)
}

func writeHelpAll(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Scenery command reference")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintln(w, "  scenery <command> [args] [flags]")
	_, _ = fmt.Fprintln(w, "  scenery help <command> [-o human|json]")
	for _, group := range helpReferenceGroups {
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintf(w, "%s:\n", group.Name)
		for _, command := range group.Commands {
			_, _ = fmt.Fprintf(w, "  %s\n", command)
		}
	}
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, `Use "scenery help <command>" for exact human-readable flags.`)
	_, _ = fmt.Fprintln(w, `Use "scenery help <command> -o json" for one machine-readable command descriptor.`)
	_, _ = fmt.Fprintln(w, `Use "scenery help --agent" for the concise AI-agent guide (.scn conventions & CLI/MCP workflow).`)
	_, _ = fmt.Fprintln(w, `Use "scenery help -o json" for the machine-readable command manifest.`)
}

func writeCommandHelp(w io.Writer, entry helpCommandEntry) {
	_, _ = fmt.Fprintln(w, entry.Summary)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Usage:")
	for _, usage := range entry.Usage {
		_, _ = fmt.Fprintf(w, "  %s\n", usage)
	}
	if len(entry.Subcommands) > 0 {
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, "Commands:")
		for _, subcommand := range entry.Subcommands {
			_, _ = fmt.Fprintf(w, "  %s\n", subcommand)
		}
	}
	if len(entry.Flags) > 0 {
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, "Flags:")
		for _, flag := range entry.Flags {
			_, _ = fmt.Fprintf(w, "  %s\n", flag)
		}
	}
	if len(entry.Notes) > 0 {
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, "Notes:")
		for _, note := range entry.Notes {
			_, _ = fmt.Fprintf(w, "  %s\n", note)
		}
	}
}

func writeHelpJSON(w io.Writer) error {
	manifest := helpManifest{
		cliPayloadIdentity: newCLIPayloadIdentity(helpManifestKind),
		Commands:           helpCommandDescriptors(helpCommands),
	}
	return writeCLIJSON(w, manifest)
}
