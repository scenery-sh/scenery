package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	appcfg "scenery.sh/internal/app"
)

type synthesizedSQLCFile struct {
	Version string                 `yaml:"version"`
	SQL     []synthesizedSQLCBlock `yaml:"sql"`
}

type synthesizedSQLCBlock struct {
	Engine  string             `yaml:"engine"`
	Schema  []string           `yaml:"schema"`
	Queries []string           `yaml:"queries"`
	Gen     synthesizedSQLCGen `yaml:"gen"`
}

type synthesizedSQLCGen struct {
	Go synthesizedSQLCGo `yaml:"go"`
}

type synthesizedSQLCGo struct {
	Package                  string                    `yaml:"package"`
	Out                      string                    `yaml:"out"`
	SQLPackage               string                    `yaml:"sql_package,omitempty"`
	EmitJSONTags             bool                      `yaml:"emit_json_tags,omitempty"`
	EmitInterface            bool                      `yaml:"emit_interface,omitempty"`
	EmitExactTableNames      bool                      `yaml:"emit_exact_table_names"`
	EmitEmptySlices          bool                      `yaml:"emit_empty_slices,omitempty"`
	EmitPointersForNullTypes bool                      `yaml:"emit_pointers_for_null_types,omitempty"`
	Overrides                []appcfg.SQLCTypeOverride `yaml:"overrides,omitempty"`
}

// synthesizeSQLCConfig discovers service db/ roots under appRoot and renders a
// deterministic sqlc v2 configuration in memory using shared defaults from
// .scenery.json (generators.sqlc). This eliminates multi-thousand-line
// repetitive sqlc.yaml files in large multi-service workspaces.
func synthesizeSQLCConfig(appRoot string, conf appcfg.SQLCGeneratorConfig, migrationByProjectedSchema map[string]string) (sqlcConfigFile, []byte, error) {
	engine := strings.ToLower(strings.TrimSpace(conf.Engine))
	if engine == "" || engine == "postgres" {
		engine = "postgresql"
	}
	goDefaults := appcfg.SQLCGoDefaultsConfig{
		PackageSuffix: "db",
		OutSubpath:    "db/gen",
	}
	if conf.Go != nil {
		goDefaults = *conf.Go
		if strings.TrimSpace(goDefaults.OutSubpath) == "" {
			goDefaults.OutSubpath = "db/gen"
		}
		if goDefaults.PackageSuffix == "" {
			goDefaults.PackageSuffix = "db"
		}
	}

	excluded := map[string]bool{}
	for _, entry := range conf.Exclude {
		excluded[filepath.ToSlash(filepath.Clean(strings.TrimSpace(entry)))] = true
	}

	candidates := map[string]bool{}
	for _, dir := range discoverDBArtifactServiceDirs(appRoot) {
		rel := filepath.ToSlash(filepath.Clean(dir))
		if excluded[rel] {
			continue
		}
		candidates[rel] = true
	}
	for dir := range conf.Packages {
		rel := filepath.ToSlash(filepath.Clean(strings.TrimSpace(dir)))
		if rel == "" || excluded[rel] {
			continue
		}
		candidates[rel] = true
	}

	dirs := make([]string, 0, len(candidates))
	for dir := range candidates {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)

	doc := synthesizedSQLCFile{Version: "2"}
	for _, dir := range dirs {
		override := lookupSQLCPackageOverride(conf.Packages, dir)
		queries := override.Queries
		if len(queries) == 0 {
			queries = discoverSQLCQueries(appRoot, dir)
		}
		if len(queries) == 0 {
			continue
		}
		schemas := override.Schema
		if len(schemas) == 0 {
			defaultSchema := filepath.ToSlash(filepath.Join(dir, "db", "schema.sql"))
			if _, hasMig := migrationByProjectedSchema[defaultSchema]; hasMig || pathExists(filepath.Join(appRoot, filepath.FromSlash(defaultSchema))) {
				schemas = []string{defaultSchema}
			} else if pathExists(filepath.Join(appRoot, filepath.FromSlash(dir), "db", "migrations")) {
				schemas = []string{filepath.ToSlash(filepath.Join(dir, "db", "migrations"))}
			} else {
				continue
			}
		}

		pkgName := strings.TrimSpace(override.Package)
		if pkgName == "" {
			pkgName = sanitizeSQLCGoPackage(filepath.Base(dir)) + goDefaults.PackageSuffix
		}
		outDir := strings.TrimSpace(override.Out)
		if outDir == "" {
			outDir = filepath.ToSlash(filepath.Join(dir, filepath.FromSlash(goDefaults.OutSubpath)))
		} else {
			outDir = filepath.ToSlash(filepath.Clean(outDir))
		}

		pkgOverrides := goDefaults.Overrides
		if override.Overrides != nil {
			pkgOverrides = *override.Overrides
		}
		doc.SQL = append(doc.SQL, synthesizedSQLCBlock{
			Engine:  engine,
			Schema:  normalizeSQLCRelativePaths(schemas),
			Queries: normalizeSQLCRelativePaths(queries),
			Gen: synthesizedSQLCGen{
				Go: synthesizedSQLCGo{
					Package:                  pkgName,
					Out:                      outDir,
					SQLPackage:               strings.TrimSpace(goDefaults.SQLPackage),
					EmitJSONTags:             goDefaults.EmitJSONTags,
					EmitInterface:            goDefaults.EmitInterface,
					EmitExactTableNames:      goDefaults.EmitExactTableNames,
					EmitEmptySlices:          goDefaults.EmitEmptySlices,
					EmitPointersForNullTypes: goDefaults.EmitPointersForNullTypes,
					Overrides:                pkgOverrides,
				},
			},
		})
	}
	if len(doc.SQL) == 0 {
		return sqlcConfigFile{}, nil, nil
	}
	data, err := yaml.Marshal(doc)
	if err != nil {
		return sqlcConfigFile{}, nil, fmt.Errorf("marshal synthesized sqlc config: %w", err)
	}
	parsed, err := parseSQLCConfigBytes("sqlc.yaml (auto-discovered)", data)
	if err != nil {
		return sqlcConfigFile{}, nil, err
	}
	return parsed, data, nil
}

func lookupSQLCPackageOverride(overrides map[string]appcfg.SQLCPackageOverride, relDir string) appcfg.SQLCPackageOverride {
	if len(overrides) == 0 {
		return appcfg.SQLCPackageOverride{}
	}
	if ov, ok := overrides[relDir]; ok {
		return ov
	}
	for key, ov := range overrides {
		if filepath.ToSlash(filepath.Clean(strings.TrimSpace(key))) == relDir {
			return ov
		}
	}
	return appcfg.SQLCPackageOverride{}
}

func discoverSQLCQueries(appRoot, relDir string) []string {
	queriesFile := filepath.ToSlash(filepath.Join(relDir, "db", "queries.sql"))
	if info, err := os.Stat(filepath.Join(appRoot, filepath.FromSlash(queriesFile))); err == nil && info.Mode().IsRegular() {
		return []string{queriesFile}
	}
	queriesDir := filepath.ToSlash(filepath.Join(relDir, "db", "queries"))
	if entries, err := os.ReadDir(filepath.Join(appRoot, filepath.FromSlash(queriesDir))); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
				return []string{queriesDir}
			}
		}
	}
	return nil
}

func normalizeSQLCRelativePaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		cleaned := filepath.ToSlash(filepath.Clean(strings.TrimSpace(p)))
		if cleaned != "" && cleaned != "." {
			out = append(out, cleaned)
		}
	}
	return out
}

func sanitizeSQLCGoPackage(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "sql"
	}
	if unicode.IsDigit(rune(out[0])) {
		return "p" + out
	}
	return out
}
