package app

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

type GeneratorsConfig struct {
	SQLC SQLCGeneratorConfig `json:"sqlc"`
}

type SQLCGeneratorConfig struct {
	Provider                string                         `json:"provider,omitempty"`
	Config                  string                         `json:"config,omitempty"`
	ProjectMigrationSchemas bool                           `json:"project_migration_schemas,omitempty"`
	AutoDiscover            bool                           `json:"auto_discover,omitempty"`
	Engine                  string                         `json:"engine,omitempty"`
	Go                      *SQLCGoDefaultsConfig          `json:"go,omitempty"`
	Packages                map[string]SQLCPackageOverride `json:"packages,omitempty"`
	Exclude                 []string                       `json:"exclude,omitempty"`
}

// SQLCGoDefaultsConfig holds shared Go codegen settings applied to every
// service discovered when generators.sqlc.auto_discover is enabled.
type SQLCGoDefaultsConfig struct {
	PackageSuffix            string             `json:"package_suffix,omitempty"`
	OutSubpath               string             `json:"out_subpath,omitempty"`
	SQLPackage               string             `json:"sql_package,omitempty"`
	EmitJSONTags             bool               `json:"emit_json_tags,omitempty"`
	EmitInterface            bool               `json:"emit_interface,omitempty"`
	EmitExactTableNames      bool               `json:"emit_exact_table_names,omitempty"`
	EmitEmptySlices          bool               `json:"emit_empty_slices,omitempty"`
	EmitPointersForNullTypes bool               `json:"emit_pointers_for_null_types,omitempty"`
	Overrides                []SQLCTypeOverride `json:"overrides,omitempty"`
}

// SQLCTypeOverride mirrors one sqlc v2 Go type override entry so apps can
// declare shared pgtype/UUID/timestamp mappings once in .scenery.json.
type SQLCTypeOverride struct {
	DBType   string `json:"db_type,omitempty" yaml:"db_type,omitempty"`
	Column   string `json:"column,omitempty" yaml:"column,omitempty"`
	Nullable bool   `json:"nullable,omitempty" yaml:"nullable,omitempty"`
	Unsigned bool   `json:"unsigned,omitempty" yaml:"unsigned,omitempty"`
	GoType   any    `json:"go_type" yaml:"go_type"`
}

// SQLCPackageOverride customizes a single discovered service directory under
// convention-driven SQLC generation (for example overriding the Go package
// name when a service directory name does not match its package name).
type SQLCPackageOverride struct {
	Package   string              `json:"package,omitempty"`
	Out       string              `json:"out,omitempty"`
	Schema    []string            `json:"schema,omitempty"`
	Queries   []string            `json:"queries,omitempty"`
	Overrides *[]SQLCTypeOverride `json:"overrides,omitempty"`
}

func validateSQLCConfig(cfg SQLCGeneratorConfig) error {
	if cfg.Provider != "" && cfg.Provider != "sqlc" {
		return fmt.Errorf("generators.sqlc.provider %q is unsupported; use \"sqlc\"", cfg.Provider)
	}
	if cfg.AutoDiscover && strings.TrimSpace(cfg.Config) != "" {
		return errors.New("generators.sqlc.auto_discover and generators.sqlc.config are mutually exclusive")
	}
	if engine := strings.ToLower(strings.TrimSpace(cfg.Engine)); engine != "" && engine != "postgresql" && engine != "postgres" {
		return fmt.Errorf("generators.sqlc.engine %q is unsupported; use \"postgresql\"", cfg.Engine)
	}
	if !cfg.AutoDiscover && (cfg.Go != nil || len(cfg.Packages) > 0 || len(cfg.Exclude) > 0 || strings.TrimSpace(cfg.Engine) != "") {
		return errors.New("generators.sqlc.go, packages, exclude, and engine require auto_discover = true")
	}
	if cfg.Go != nil {
		if subpath := strings.TrimSpace(cfg.Go.OutSubpath); subpath != "" {
			clean := filepath.Clean(filepath.FromSlash(subpath))
			if filepath.IsAbs(subpath) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
				return fmt.Errorf("generators.sqlc.go.out_subpath %q must be a clean relative path", subpath)
			}
		}
		for i, ov := range cfg.Go.Overrides {
			if strings.TrimSpace(ov.DBType) == "" && strings.TrimSpace(ov.Column) == "" {
				return fmt.Errorf("generators.sqlc.go.overrides[%d] must set db_type or column", i)
			}
			if ov.GoType == nil {
				return fmt.Errorf("generators.sqlc.go.overrides[%d] must set go_type", i)
			}
		}
	}
	for _, ex := range cfg.Exclude {
		trimmed := strings.TrimSpace(ex)
		clean := filepath.Clean(filepath.FromSlash(trimmed))
		if trimmed == "" || filepath.IsAbs(trimmed) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("generators.sqlc.exclude %q must be a workspace-relative path", ex)
		}
	}
	for dir, pkg := range cfg.Packages {
		trimmed := strings.TrimSpace(dir)
		clean := filepath.Clean(filepath.FromSlash(trimmed))
		if trimmed == "" || filepath.IsAbs(trimmed) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("generators.sqlc.packages key %q must be a workspace-relative path", dir)
		}
		if out := strings.TrimSpace(pkg.Out); out != "" {
			cleanOut := filepath.Clean(filepath.FromSlash(out))
			if filepath.IsAbs(out) || cleanOut == "." || cleanOut == ".." || strings.HasPrefix(cleanOut, ".."+string(filepath.Separator)) {
				return fmt.Errorf("generators.sqlc.packages.%s.out %q must be a workspace-relative path", dir, out)
			}
		}
		if pkg.Overrides != nil {
			for i, ov := range *pkg.Overrides {
				if strings.TrimSpace(ov.DBType) == "" && strings.TrimSpace(ov.Column) == "" {
					return fmt.Errorf("generators.sqlc.packages.%s.overrides[%d] must set db_type or column", dir, i)
				}
				if ov.GoType == nil {
					return fmt.Errorf("generators.sqlc.packages.%s.overrides[%d] must set go_type", dir, i)
				}
			}
		}
	}
	return nil
}
