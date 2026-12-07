package main

type packageLayerRule struct {
	Name             string
	PathPrefixes     []string
	ForbiddenImports []string
	AllowTestImports []string
}

var packageLayerRules = []packageLayerRule{
	{
		// Application-facing SDK packages reach the runtime only through the
		// internal/appsdk host the runtime registers, so importing them never
		// links the runtime's implementation closure (assistant, MCP, durable
		// store) or compiler/CLI layers into application packages and their tests.
		Name:         "application SDK packages stay free of the runtime, compiler, and CLI",
		PathPrefixes: []string{"auth/", "db/", "errs/", "object/", "storage/", "datasource/", "internal/appsdk/", "internal/authdb/", "runtime/shared/"},
		ForbiddenImports: []string{
			"scenery.sh/runtime",
			"scenery.sh/internal/uigen",
			"scenery.sh/ui",
			"scenery.sh/cmd/scenery",
			"scenery.sh/internal/compiler",
			"scenery.sh/internal/parse",
			"scenery.sh/internal/scn",
		},
		AllowTestImports: []string{"scenery.sh/runtime"},
	},
	{
		Name:         "optional UI consumes the canonical graph without compiler or generation orchestration",
		PathPrefixes: []string{"internal/uigen/", "internal/clientprojection/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/compiler", "scenery.sh/internal/generate",
			"scenery.sh/internal/generate/api", "scenery.sh/internal/workspacetx",
			"scenery.sh/runtime", "scenery.sh/auth",
		},
	},
	{
		Name:         "OpenAPI projection consumes the canonical graph without compiler or generation orchestration",
		PathPrefixes: []string{"internal/openapiprojection/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/compiler", "scenery.sh/internal/generate",
			"scenery.sh/internal/generate/api", "scenery.sh/internal/workspacetx",
			"scenery.sh/runtime", "scenery.sh/auth",
		},
		AllowTestImports: []string{"scenery.sh/internal/compiler"},
	},
	{
		Name:             "backend compilation and runtime stay free of optional UI rendering and assets",
		PathPrefixes:     []string{"internal/compiler/", "internal/graph/", "runtime/"},
		ForbiddenImports: []string{"scenery.sh/internal/uigen", "scenery.sh/ui"},
	},
	{
		// Compiler-side packages need only the contract value types, so they
		// depend on internal/contract and
		// internal/contractpolicy directly and stay runtime-free. Importing the
		// façade here silently relinks that whole closure into every one of
		// these test binaries.
		Name: "compiler-side packages stay free of the app runtime",
		PathPrefixes: []string{
			"internal/scn/", "internal/graph/", "internal/compiler/", "internal/generate/",
			"internal/evolution/", "internal/contractagent/",
			"internal/build/", "internal/workspacetx/",
			"internal/contract/", "internal/contractpolicy/",
		},
		ForbiddenImports: []string{
			"scenery.sh",
			"scenery.sh/runtime",
		},
	},
	{
		Name:         "internal/scn stays foundational",
		PathPrefixes: []string{"internal/scn/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/graph",
			"scenery.sh/internal/compiler",
			"scenery.sh/internal/evolution",
			"scenery.sh/internal/generate",
			"scenery.sh/internal/contractagent",
		},
	},
	{
		Name:         "internal/spec stays foundational",
		PathPrefixes: []string{"internal/spec/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/scn",
			"scenery.sh/internal/graph",
			"scenery.sh/internal/compiler",
			"scenery.sh/internal/evolution",
			"scenery.sh/internal/generate",
			"scenery.sh/internal/contractagent",
		},
	},
	{
		Name:         "internal/graph stays below compiler and workflows",
		PathPrefixes: []string{"internal/graph/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/compiler",
			"scenery.sh/internal/evolution",
			"scenery.sh/internal/generate",
			"scenery.sh/internal/contractagent",
		},
	},
	{
		Name:         "internal/mcpprojection consumes the canonical graph directly",
		PathPrefixes: []string{"internal/mcpprojection/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/compiler",
			"scenery.sh/internal/parse",
			"scenery.sh/internal/scn",
			"scenery.sh/internal/generate",
			"scenery.sh/internal/build",
		},
	},
	{
		Name:         "internal/compiler stays pure and below workflows",
		PathPrefixes: []string{"internal/compiler/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/evolution",
			"scenery.sh/internal/generate",
			"scenery.sh/internal/contractagent",
			"scenery.sh/internal/parse",
			"scenery.sh/internal/postgresdb",
			"github.com/jackc/pgx/v5",
		},
	},
	{
		Name:         "internal/app and internal/appconfig stay free of PostgreSQL drivers",
		PathPrefixes: []string{"internal/app/", "internal/appconfig/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/postgresdb",
			"github.com/jackc/pgx/v5",
		},
	},
	{
		Name:         "internal/gotarget stays a Go-target leaf",
		PathPrefixes: []string{"internal/gotarget/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/compiler",
			"scenery.sh/internal/parse",
			"scenery.sh/internal/generate",
			"scenery.sh/internal/build",
			"scenery.sh/cmd/scenery",
		},
	},
	{
		Name:         "internal/devcache stays a cache-root leaf",
		PathPrefixes: []string{"internal/devcache/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/build",
			"scenery.sh/internal/generate",
			"scenery.sh/internal/compiler",
			"scenery.sh/internal/parse",
			"scenery.sh/internal/doctor",
			"scenery.sh/cmd/scenery",
		},
	},
	{
		Name:         "internal/generate stays independent from mutation workflows",
		PathPrefixes: []string{"internal/generate/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/evolution",
			"scenery.sh/internal/contractagent",
		},
	},
	{
		Name:         "internal/generate/api stays a stdlib generate leaf",
		PathPrefixes: []string{"internal/generate/api/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/generate",
			"scenery.sh/internal/compiler",
			"scenery.sh/internal/parse",
			"scenery.sh/internal/tscheck",
			"scenery.sh/internal/toolchain",
			"scenery.sh/internal/evolution",
			"scenery.sh/internal/build",
			"scenery.sh/internal/contractagent",
		},
	},
	{
		Name:         "internal/evolution stays below protocol composition",
		PathPrefixes: []string{"internal/evolution/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/contractagent",
			"scenery.sh/internal/generate",
		},
	},
	{
		Name:         "runtime packages stay independent from CLI/dev dashboard",
		PathPrefixes: []string{"runtime/"},
		ForbiddenImports: []string{
			"scenery.sh/cmd/scenery",
			"scenery.sh/internal/devdash",
			"scenery.sh/internal/parse",
			"scenery.sh/internal/scn",
			"scenery.sh/internal/graph",
			"scenery.sh/internal/compiler",
			"scenery.sh/internal/evolution",
			"scenery.sh/internal/generate",
			"scenery.sh/internal/contractagent",
		},
	},
	{
		Name:         "internal/build stays below CLI",
		PathPrefixes: []string{"internal/build/"},
		ForbiddenImports: []string{
			"scenery.sh/cmd/scenery",
			"scenery.sh/internal/generate",
		},
		AllowTestImports: []string{"scenery.sh/internal/generate"},
	},
	{
		Name:         "internal/doctor stays free of build and generate",
		PathPrefixes: []string{"internal/doctor/"},
		ForbiddenImports: []string{
			"scenery.sh/internal/build",
			"scenery.sh/internal/generate",
		},
	},
	{
		Name:         "localproxy stays independent from app build/runtime internals",
		PathPrefixes: []string{"internal/localproxy/"},
		ForbiddenImports: []string{
			"scenery.sh/cmd/scenery",
			"scenery.sh/internal/build",
		},
	},
}
