package compiler

import (
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"scenery.sh/internal/postgresname"
)

type SQLRequirementKind string

const (
	SQLDataSource   SQLRequirementKind = "data_source"
	SQLStandardAuth SQLRequirementKind = "standard_auth"
	SQLDomainEvents SQLRequirementKind = "domain_events"
	SQLDurable      SQLRequirementKind = "durable_execution"
)

// SQLRequirement preserves declaration identity independently of the shared
// physical binding. Framework registrations use the reserved scenery schema;
// they do not manufacture an application data-source declaration.
type SQLRequirement struct {
	Kind         SQLRequirementKind `json:"kind"`
	Address      string             `json:"address,omitempty"`
	ConfigPath   string             `json:"config_path,omitempty"`
	Provider     string             `json:"provider,omitempty"`
	Capabilities []string           `json:"capabilities"`
	Name         string             `json:"name"`
	Schema       string             `json:"schema"`
	Lifecycle    string             `json:"lifecycle"`
	Consumers    []string           `json:"consumers"`
	ConsumerDirs []string           `json:"consumer_dirs,omitempty"`
	Origin       Origin             `json:"origin"`
}

// SQLRequirements is immutable compilation data, not allocation state or a
// database connection. An environment can supply these bindings externally.
type SQLRequirements []SQLRequirement

type SQLBinding struct {
	Name   string
	Schema string
	Dirs   []string
}

func (requirements SQLRequirements) Binding(name string) (SQLBinding, bool) {
	var found bool
	var out SQLBinding
	for _, requirement := range requirements {
		if requirement.Name == name {
			if !found {
				out = SQLBinding{Name: requirement.Name, Schema: requirement.Schema}
				found = true
			}
			out.Dirs = append(out.Dirs, requirement.ConsumerDirs...)
		}
	}
	if !found {
		return SQLBinding{}, false
	}
	sort.Strings(out.Dirs)
	out.Dirs = slices.Compact(out.Dirs)
	return out, true
}

// Bindings returns the distinct local SQL bindings.
func (requirements SQLRequirements) Bindings() []SQLBinding {
	byName := map[string]*SQLBinding{}
	for _, requirement := range requirements {
		entry := byName[requirement.Name]
		if entry == nil {
			entry = &SQLBinding{Name: requirement.Name, Schema: requirement.Schema}
			byName[requirement.Name] = entry
		}
		entry.Dirs = append(entry.Dirs, requirement.ConsumerDirs...)
	}
	bindings := make([]SQLBinding, 0, len(byName))
	for _, binding := range byName {
		sort.Strings(binding.Dirs)
		binding.Dirs = slices.Compact(binding.Dirs)
		bindings = append(bindings, *binding)
	}
	sort.Slice(bindings, func(i, j int) bool { return bindings[i].Name < bindings[j].Name })
	return bindings
}

func resourceSourceDir(resource Resource, sourceMap map[string]SourceRecord) string {
	sourceID := strings.TrimSpace(resource.Origin.SourceID)
	if sourceID == "" && resource.Origin.DeclarationRange != nil {
		sourceID = strings.TrimSpace(resource.Origin.DeclarationRange.SourceID)
	}
	if sourceID == "" {
		return ""
	}
	if record, ok := sourceMap[sourceID]; ok && strings.TrimSpace(record.URI) != "" {
		sourceID = strings.TrimSpace(record.URI)
	}
	dir := filepath.ToSlash(filepath.Dir(filepath.FromSlash(sourceID)))
	if dir == "" || dir == "." || strings.HasPrefix(dir, "..") || filepath.IsAbs(dir) {
		return ""
	}
	return dir
}

// ProjectSQLRequirements uses the same service, dependency and durable
// registration projections as generation. authEnabled is the existing selected
// standard-auth registration flag, not an inferred Go import or SQL file.
func ProjectSQLRequirements(resources []Resource, authEnabled bool) (SQLRequirements, []Diagnostic) {
	return ProjectSQLRequirementsWithSourceMap(resources, nil, authEnabled)
}

// ProjectSQLRequirementsWithSourceMap projects SQL requirements while resolving
// hashed resource SourceIDs through manifest.SourceMap so nested module
// directories (such as solar/tariffs) populate ConsumerDirs accurately.
func ProjectSQLRequirementsWithSourceMap(resources []Resource, sourceMap map[string]SourceRecord, authEnabled bool) (SQLRequirements, []Diagnostic) {
	byAddress := resourcesByAddress(&Manifest{Resources: resources})
	byRequirement := map[string]*SQLRequirement{}
	var diagnostics []Diagnostic
	for _, service := range RuntimeServices(resources) {
		dependencies, err := ServiceGoDependencies(byAddress, service)
		if err != nil {
			diagnostics = append(diagnostics, dataDiagnostic("SCN2505", err.Error(), service))
			continue
		}
		for _, dependency := range dependencies {
			if dependency.Resolver != "sql" {
				continue
			}
			instance := byAddress[dependency.Address]
			requirement := byRequirement[instance.Address]
			if requirement == nil {
				schema, err := sqlBindingSchema(dependency.RuntimeName)
				if err != nil {
					diagnostics = append(diagnostics, dataDiagnostic("SCN2505", fmt.Sprintf("SQL binding %q has an invalid schema: %v; set data_source config.database to a valid logical name", dependency.RuntimeName, err), instance))
					continue
				}
				requirement = &SQLRequirement{Kind: SQLDataSource, Address: instance.Address, Name: dependency.RuntimeName, Schema: schema,
					Provider:     resolveResourceRef(instance, refString(instance.Spec["provider"]), "provider"),
					Capabilities: sortedSQLRequirementCapabilities(instance), Lifecycle: stringValue(instance.Spec["lifecycle"]), Origin: instance.Origin}
				byRequirement[instance.Address] = requirement
			}
			requirement.Consumers = append(requirement.Consumers, service.Address)
			if dir := resourceSourceDir(service, sourceMap); dir != "" {
				requirement.ConsumerDirs = append(requirement.ConsumerDirs, dir)
			}
		}
		for _, execution := range DurableExecutionsForOperations(resources, ServiceOperations(resources, service)) {
			engineAddress := resolveResourceRef(execution, refString(execution.Spec["engine"]), "execution_engine")
			engine, ok := byAddress[engineAddress]
			if !ok {
				diagnostics = append(diagnostics, dataDiagnostic("SCN2505", "durable execution requires a resolved engine before SQL binding", execution))
				continue
			}
			requirement := byRequirement[engine.Address]
			if requirement == nil {
				requirement = &SQLRequirement{Kind: SQLDurable, Address: engine.Address, Name: "scenery", Schema: "scenery",
					Provider:     resolveResourceRef(engine, refString(engine.Spec["provider"]), "provider"),
					Capabilities: sortedSQLRequirementCapabilities(engine), Lifecycle: stringValue(engine.Spec["lifecycle"]), Origin: engine.Origin}
				byRequirement[engine.Address] = requirement
			}
			requirement.Consumers = append(requirement.Consumers, execution.Address)
		}
	}
	var events []string
	for _, resource := range resources {
		if resource.Kind == "scenery.event" {
			events = append(events, resource.Address)
		}
	}
	if len(events) > 0 {
		byRequirement["domain_events"] = &SQLRequirement{Kind: SQLDomainEvents,
			Capabilities: []string{}, Name: "scenery", Schema: "scenery", Lifecycle: "managed", Consumers: events, Origin: Origin{Kind: "framework"}}
	}
	result := make(SQLRequirements, 0, len(byRequirement)+1)
	for _, requirement := range byRequirement {
		sort.Strings(requirement.Consumers)
		requirement.Consumers = slices.Compact(requirement.Consumers)
		sort.Strings(requirement.ConsumerDirs)
		requirement.ConsumerDirs = slices.Compact(requirement.ConsumerDirs)
		result = append(result, *requirement)
	}
	if authEnabled {
		result = append(result, SQLRequirement{Kind: SQLStandardAuth, ConfigPath: ".scenery.json#auth.enabled", Provider: "std.provider.standard_auth",
			Capabilities: []string{}, Name: "scenery", Schema: "scenery", Lifecycle: "managed", Consumers: []string{}, Origin: Origin{Kind: "framework"}})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Kind != result[j].Kind {
			return result[i].Kind < result[j].Kind
		}
		return result[i].Address < result[j].Address
	})
	schemaOwners := map[string]string{}
	for _, requirement := range result {
		if previous := schemaOwners[requirement.Schema]; previous != "" && previous != requirement.Name {
			diagnostics = append(diagnostics, dataDiagnostic("SCN2505", fmt.Sprintf("SQL bindings %q and %q both map to schema %q; use distinct config.database names or one explicit shared binding", previous, requirement.Name, requirement.Schema), byAddress[requirement.Address]))
		}
		schemaOwners[requirement.Schema] = requirement.Name
	}
	return result, diagnostics
}

func sortedSQLRequirementCapabilities(resource Resource) []string {
	capabilities := append([]string{}, stringValues(resource.Spec["require_capabilities"])...)
	sort.Strings(capabilities)
	return capabilities
}

func sqlBindingSchema(name string) (string, error) {
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			continue
		}
		return "", fmt.Errorf("use lowercase letters, numbers, dots, underscores, or dashes")
	}
	schema, err := postgresname.SchemaNameFor(name)
	if err == nil && len(schema) > 63 {
		return "", fmt.Errorf("PostgreSQL schema names must not exceed 63 bytes")
	}
	return schema, err
}
