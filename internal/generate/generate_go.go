package generate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/format"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"scenery.sh/internal/appwalk"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/machine"
)

type GenerateResult struct {
	Changed []string `json:"changed"`
	Checked []string `json:"checked"`
	// Digests of the bytes actually accepted by inspection, or the exact
	// replacement bytes for a successfully published change.
	outputDigests map[string]string
	// Compilation is the exact snapshot that produced these artifacts. Response
	// adapters must use it instead of compiling a potentially newer revision.
	Compilation *compiler.Result `json:"-"`
}

type generatedFile struct {
	Path   string
	Bytes  []byte
	Remove bool
}

func GenerateGoContracts(root string, check bool) (GenerateResult, error) {
	return GenerateWithContext(context.Background(), root, "contracts", check)
}

// GenerateAll publishes the ordinary Go packages and selected TypeScript
// clients as one artifact set. Private executable composition stays in cache.
func GenerateAll(root string, check bool) (GenerateResult, error) {
	return GenerateWithContext(context.Background(), root, "", check)
}

// GenerateGoContractsFromResult renders one immutable compiler snapshot.
func GenerateGoContractsFromResult(result *compiler.Result, check bool) (GenerateResult, error) {
	return GenerateSnapshotWithContext(context.Background(), result, "contracts", check)
}

func renderGoContractFiles(result *Result) ([]generatedFile, error) {
	files, err := renderExpectedGoPackageFiles(result)
	if err != nil {
		return nil, err
	}
	return includeStaleGeneratedFilesOf(result, result.Root, files, goGeneratedDescriptorNames(), protectedGoGeneratedDescriptors(result))
}

func renderExpectedGoContractFiles(result *Result) ([]generatedFile, error) {
	input := newProjectionInput(result)
	files, err := renderGoPackageProjection(result, input)
	if err != nil {
		return nil, err
	}
	if usesGoImplementation(result.Manifest.Resources) {
		applicationFiles, err := renderExpectedGoApplicationFiles(result, input)
		if err != nil {
			return nil, err
		}
		files = append(files, applicationFiles...)
	}
	return files, nil
}

func renderGoPackages(result *Result) ([]generatedFile, error) {
	if err := validateInvariantPackageABIs(result); err != nil {
		return nil, err
	}
	idx := newResourceIndex(result.Manifest.Resources)
	modules := localModules(result.Manifest.Resources)
	if len(modules) == 0 {
		return nil, nil
	}
	perModule := make([][]generatedFile, len(modules))
	errs := make([]error, len(modules))
	workers := min(16, max(4, runtime.GOMAXPROCS(0)), len(modules))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= len(modules) {
					return
				}
				perModule[i], errs[i] = generateModuleContract(result, idx, modules[i])
			}
		})
	}
	wg.Wait()
	var files []generatedFile
	for i := range modules {
		if errs[i] != nil {
			return nil, errs[i]
		}
		files = append(files, perModule[i]...)
	}
	return files, nil
}

func finishGeneratedFiles(root string, files []generatedFile, check bool, staleMessage string) (GenerateResult, error) {
	generated, err := inspectGeneratedFiles(root, files)
	if err != nil {
		return generated, err
	}
	if !check && len(generated.Changed) > 0 {
		if err := atomicWriteSet(root, files); err != nil {
			return generated, err
		}
	}
	if check && len(generated.Changed) > 0 {
		return generated, fmt.Errorf("%s: %s", staleMessage, strings.Join(generated.Changed, ", "))
	}
	return generated, nil
}

func validateInvariantPackageABIs(result *Result) error {
	if result == nil || result.Manifest == nil {
		return nil
	}
	seen := map[string]string{}
	idx := newResourceIndex(result.Manifest.Resources)
	for _, module := range localModuleInstances(result.Manifest.Resources) {
		instance := moduleInstancePath(module)
		contractImport, ok := idx.contractImport(instance)
		if !ok {
			continue
		}
		implementationImport := strings.TrimSuffix(contractImport, "/scenerycontract")
		revision, err := packageABIRevision(implementationImport, idx.moduleResources(instance), idx)
		if err != nil {
			return err
		}
		if current := seen[contractImport]; current != "" && current != revision {
			return fmt.Errorf("module inputs change exported Go ABI for %s; every instance of one package must share package_contract_abi_revision", contractImport)
		}
		seen[contractImport] = revision
	}
	return nil
}

func inspectGeneratedFiles(root string, files []generatedFile) (GenerateResult, error) {
	result := GenerateResult{Changed: []string{}, Checked: []string{}, outputDigests: make(map[string]string, len(files))}
	seen := map[string]bool{}
	for _, file := range files {
		path := filepath.Clean(file.Path)
		if seen[path] {
			return result, fmt.Errorf("generated artifact path collision: %s", path)
		}
		seen[path] = true
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return result, fmt.Errorf("generated artifact escapes app root: %s", path)
		}
		rel = filepath.ToSlash(rel)
		result.Checked = append(result.Checked, rel)
		if err := rejectGeneratedPathSymlinks(root, path); err != nil {
			return result, err
		}
		if file.Remove {
			if _, statErr := os.Lstat(path); statErr == nil {
				result.Changed = append(result.Changed, rel)
			} else if !os.IsNotExist(statErr) {
				return result, statErr
			}
			continue
		}
		current, readErr := os.ReadFile(path)
		if readErr != nil && !os.IsNotExist(readErr) {
			return result, readErr
		}
		// Descriptors can match despite a different producer stamp. Hash
		// the bytes we saw, not a reconstruction from the current producer.
		if readErr != nil || !generatedFileBytesEqual(path, current, file.Bytes) {
			result.Changed = append(result.Changed, rel)
			current = file.Bytes
		}
		sum := sha256.Sum256(current)
		result.outputDigests[rel] = "sha256:" + hex.EncodeToString(sum[:])
	}
	sort.Strings(result.Changed)
	sort.Strings(result.Checked)
	return result, nil
}

type generatedArtifactIdentitySpec struct {
	kind   string
	schema any
}

func generatedArtifactSpec(name string) (generatedArtifactIdentitySpec, bool) {
	specifications := map[string]generatedArtifactIdentitySpec{
		"scenery.package-generated.json":           {goPackageDescriptorKind, goPackageSchemaDescriptor},
		"scenery.generated.json":                   {goApplicationDescriptorKind, goApplicationSchemaDescriptor},
		"scenery.typescript-client-generated.json": {typeScriptDescriptorKind, typeScriptSchemaDescriptor},
	}
	specification, ok := specifications[name]
	return specification, ok
}

func generatedFileBytesEqual(path string, current, expected []byte) bool {
	if bytes.Equal(current, expected) {
		return true
	}
	specification, ok := generatedArtifactSpec(filepath.Base(path))
	if !ok {
		return false
	}
	decode := func(encoded []byte) (map[string]any, bool) {
		var identity struct{ machine.ArtifactIdentity }
		if err := json.Unmarshal(encoded, &identity); err != nil || machine.ValidateArtifactIdentity(identity.ArtifactIdentity, specification.kind, specification.schema, "regenerate") != nil {
			return nil, false
		}
		var value map[string]any
		if err := json.Unmarshal(encoded, &value); err != nil {
			return nil, false
		}
		delete(value, "producer")
		return value, true
	}
	currentValue, currentOK := decode(current)
	expectedValue, expectedOK := decode(expected)
	if !currentOK || !expectedOK {
		return false
	}
	currentCanonical, _ := json.Marshal(currentValue)
	expectedCanonical, _ := json.Marshal(expectedValue)
	return bytes.Equal(currentCanonical, expectedCanonical)
}

func skipGeneratedArtifactScanDirectory(name string) bool {
	return strings.HasPrefix(name, ".") || appwalk.SkipDirName(name)
}

func verifyGeneratedDescriptorWithExpected(path string, expected map[string][]byte) ([]string, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	var descriptor struct {
		machine.ArtifactIdentity
		ContentDigest string   `json:"content_digest"`
		Files         []string `json:"files"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&descriptor); err != nil {
		return nil, false, fmt.Errorf("read generated descriptor %s: %w", path, err)
	} else if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, false, fmt.Errorf("read generated descriptor %s: unexpected trailing JSON", path)
	}
	want, ok := generatedArtifactSpec(filepath.Base(path))
	// Ownership is content evidence, not protocol compatibility. A previous
	// schema/spec digest does not authorize old semantics, but it must not make
	// unchanged generated bytes impossible to replace with the current renderer.
	if !ok || descriptor.Kind != want.kind || !isCanonicalSHA256Digest(descriptor.SchemaRevision) || !isCanonicalSHA256Digest(descriptor.SpecRevision) || !isCanonicalSHA256Digest(descriptor.ContentDigest) {
		return nil, false, nil
	}
	base := filepath.Dir(path)
	artifacts := make([]generatedFile, 0, len(descriptor.Files))
	seen := map[string]bool{}
	for _, relative := range descriptor.Files {
		clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(relative)))
		if relative == "" || filepath.IsAbs(relative) || clean == ".." || strings.HasPrefix(clean, "../") || clean != filepath.ToSlash(relative) || seen[clean] {
			return nil, false, fmt.Errorf("generated descriptor %s has an unsafe owned path %q", path, relative)
		}
		seen[clean] = true
		owned := filepath.Join(base, filepath.FromSlash(clean))
		if !pathWithin(base, owned) {
			return nil, false, fmt.Errorf("generated descriptor %s file escapes its output root: %s", path, relative)
		}
		if err := rejectGeneratedPathSymlinks(base, owned); err != nil {
			return nil, false, err
		}
		info, statErr := os.Lstat(owned)
		var contents []byte
		if os.IsNotExist(statErr) {
			// A missing output may be restored only when expected bytes complete
			// the descriptor's original aggregate digest. No guessed ownership.
			var exists bool
			contents, exists = expected[owned]
			if !exists {
				return nil, false, nil
			}
		} else {
			if statErr != nil || !info.Mode().IsRegular() {
				return nil, false, nil
			}
			contents, err = os.ReadFile(owned)
			if err != nil {
				return nil, false, err
			}
		}
		if !trustedGeneratedArtifact(filepath.Base(path), clean, contents) {
			return nil, false, fmt.Errorf("generated descriptor %s claims unmarked artifact %s", path, relative)
		}
		artifacts = append(artifacts, generatedFile{Path: owned, Bytes: contents})
	}
	if artifactDigest(base, artifacts) != descriptor.ContentDigest {
		return nil, false, nil
	}
	return append([]string(nil), descriptor.Files...), true, nil
}

func trustedGeneratedArtifact(_, _ string, contents []byte) bool {
	return bytes.HasPrefix(contents, []byte("// Code generated for the application. DO NOT EDIT.")) ||
		bytes.HasPrefix(contents, []byte("// Code generated by Scenery. DO NOT EDIT.")) ||
		bytes.HasPrefix(contents, []byte("// Code generated by Scenery "+"vN"+"ext. DO NOT EDIT.")) ||
		bytes.HasPrefix(contents, []byte("/* Code generated by Scenery. DO NOT EDIT. */")) ||
		bytes.HasPrefix(contents, []byte("{\n  \"_generated\": \"Code generated by Scenery. DO NOT EDIT.\""))
}

func protectedGoGeneratedDescriptors(result *Result) map[string]bool {
	return map[string]bool{}
}

func localModules(resources []Resource) []Resource {
	byPackage := map[string]Resource{}
	for _, r := range resources {
		if r.Kind == "scenery.module" {
			root, _ := r.Spec["workspace_package_root"].(string)
			if root == "" {
				source, _ := r.Spec["source"].(string)
				if strings.HasPrefix(source, "./") || strings.HasPrefix(source, "../") {
					root = source
				}
			}
			if root == "" {
				continue
			}
			metadata, _ := r.Spec["package"].(map[string]any)
			goContract, _ := metadata["go_contract"].(map[string]any)
			if stringValue(goContract["import_path"]) == "" {
				continue
			}
			key := filepath.ToSlash(filepath.Clean(root))
			if importPath, ok := moduleContractImportPath(resources, moduleInstancePath(r)); ok {
				key = importPath
			}
			if current, exists := byPackage[key]; !exists || moduleInstancePath(r) < moduleInstancePath(current) {
				byPackage[key] = r
			}
		}
	}
	modules := make([]Resource, 0, len(byPackage))
	for _, module := range byPackage {
		modules = append(modules, module)
	}
	sort.Slice(modules, func(i, j int) bool { return moduleInstancePath(modules[i]) < moduleInstancePath(modules[j]) })
	return modules
}

func localModuleInstances(resources []Resource) []Resource {
	var modules []Resource
	for _, resource := range resources {
		if resource.Kind != "scenery.module" {
			continue
		}
		metadata, _ := resource.Spec["package"].(map[string]any)
		if (metadata["rust_contract"] != nil || metadata["js_contract"] != nil || metadata["python_contract"] != nil) && metadata["go_contract"] == nil {
			continue
		}
		root, _ := resource.Spec["workspace_package_root"].(string)
		source, _ := resource.Spec["source"].(string)
		if root != "" || strings.HasPrefix(source, "./") || strings.HasPrefix(source, "../") {
			modules = append(modules, resource)
		}
	}
	sort.Slice(modules, func(i, j int) bool { return moduleInstancePath(modules[i]) < moduleInstancePath(modules[j]) })
	return modules
}

// Planning and rendering use the same public package artifact layout.
func goPackageArtifactPaths(result *Result, module Resource) []string {
	source := stringValue(module.Spec["workspace_package_root"])
	if source == "" {
		source = stringValue(module.Spec["source"])
	}
	root := filepath.Join(result.Root, filepath.FromSlash(source), "scenerycontract")
	return []string{filepath.Join(root, "types.gen.go"), filepath.Join(root, "contract.gen.go"), filepath.Join(root, "scenery.package-generated.json")}
}

func generateModuleContract(result *Result, idx *resourceIndex, module Resource) ([]generatedFile, error) {
	source, _ := module.Spec["workspace_package_root"].(string)
	if source == "" {
		source, _ = module.Spec["source"].(string)
	}
	paths := goPackageArtifactPaths(result, module)
	contractDir := filepath.Dir(paths[0])
	resources := idx.moduleResources(moduleInstancePath(module))
	packageBlock := findPackageBlock(result.Sources, source)
	metadata, _ := module.Spec["package"].(map[string]any)
	goContract, _ := metadata["go_contract"].(map[string]any)
	importPath := stringValue(goContract["import_path"])
	if importPath == "" && packageBlock != nil {
		for _, child := range packageBlock.Blocks {
			if child.Type == "go_contract" {
				importPath, _ = literalString(child, "import_path")
			}
		}
	}
	if importPath == "" {
		return nil, fmt.Errorf("module %s package has no go_contract.import_path", moduleInstancePath(module))
	}
	abiRevision, err := packageABIRevision(importPath, resources, idx)
	if err != nil {
		return nil, err
	}
	clientOperations, err := projectedGoClientOperations(resources, idx)
	if err != nil {
		return nil, err
	}
	contractResources, embeddedTypes, err := goContractTypeClosure(moduleInstancePath(module), resources, idx, clientOperations)
	if err != nil {
		return nil, err
	}
	// Embedded client types can have module-specific names. Keep the shared
	// index immutable while sibling modules render concurrently.
	typeUniverse := idx.byAddress
	if len(embeddedTypes) > 0 {
		typeUniverse = maps.Clone(typeUniverse)
		for _, resource := range contractResources {
			if embeddedTypes[resource.Address] {
				typeUniverse[resource.Address] = resource
			}
		}
	}
	typeResolver := indexedGoContractTypeResolver(moduleInstancePath(module), typeUniverse, embeddedTypes)
	typesSource := renderContractTypesResolved(contractResources, typeResolver)
	if err := typeResolver.Err(); err != nil {
		return nil, err
	}
	packageIdentity := defaultString(stringValue(metadata["name"]), module.Name)
	if packageBlock != nil {
		if len(packageBlock.Labels) > 0 && strings.TrimSpace(packageBlock.Labels[0]) != "" {
			packageIdentity = packageBlock.Labels[0]
		}
	}
	apiResolver := indexedGoContractTypeResolver(moduleInstancePath(module), typeUniverse, embeddedTypes)
	contractSource, err := renderContractAPI(packageIdentity, importPath, abiRevision, resources, idx, apiResolver)
	if err != nil {
		return nil, err
	}
	if err := apiResolver.Err(); err != nil {
		return nil, err
	}
	formattedTypes, err := format.Source([]byte(typesSource))
	if err != nil {
		return nil, fmt.Errorf("format %s types: %w\n%s", moduleInstancePath(module), err, typesSource)
	}
	formattedContract, err := format.Source([]byte(contractSource))
	if err != nil {
		return nil, fmt.Errorf("format %s contract: %w\n%s", moduleInstancePath(module), err, contractSource)
	}
	artifactFiles := []generatedFile{{Path: paths[0], Bytes: formattedTypes}, {Path: paths[1], Bytes: formattedContract}}
	descriptor := addGeneratedArtifactIdentity(map[string]any{
		"artifact_kind": "go_package_contract",
		"package":       packageIdentity, "package_identity": packageIdentity,
		"import_path": importPath + "/scenerycontract", "package_contract_abi_revision": abiRevision,
		"go_implementation_abi_range": ">=1.0.0, <2.0.0", "runtime_abi_range": "scenery.go-runtime/v1",
		"capability_interface_abi_ranges": packageCapabilityABIRanges(resources, idx),
		"content_digest":                  artifactDigest(contractDir, artifactFiles), "generator": "scenery.generate.go",
		"covered": packageDeclarationKeys(resources), "files": generatedFilePaths(contractDir, artifactFiles),
	}, goPackageDescriptorKind, goPackageSchemaDescriptor, result.Manifest.SpecRevision)
	descriptorBytes, _ := json.MarshalIndent(descriptor, "", "  ")
	descriptorBytes = append(descriptorBytes, '\n')
	return append(artifactFiles, generatedFile{Path: paths[2], Bytes: descriptorBytes}), nil
}

func resourceAddresses(resources []Resource) []string {
	out := make([]string, len(resources))
	for i, r := range resources {
		out[i] = r.Address
	}
	return out
}

func packageDeclarationKeys(resources []Resource) []string {
	keys := make([]string, 0, len(resources))
	for _, resource := range resources {
		kind := strings.TrimPrefix(resource.Kind, "scenery.")
		keys = append(keys, kind+"."+resource.Name)
	}
	return canonicalStrings(keys)
}

func packageCapabilityABIRanges(resources []Resource, idx *resourceIndex) map[string]string {
	ranges := map[string]string{}
	for _, service := range resources {
		if service.Kind != "scenery.service" {
			continue
		}
		dependencies, err := compiler.ServiceGoDependencies(idx.byAddress, service)
		if err != nil {
			continue
		}
		for _, dependency := range dependencies {
			ranges[dependency.ImportPath] = dependency.CapabilityABI
		}
	}
	return ranges
}

func findPackageBlock(sources []*Source, moduleSource string) *Block {
	prefix := strings.TrimPrefix(filepath.ToSlash(moduleSource), "./") + "/"
	for _, source := range sources {
		if !strings.HasPrefix(source.Relative, prefix) {
			continue
		}
		for _, block := range source.Blocks {
			if block.Type == "package" {
				return block
			}
		}
	}
	return nil
}

func packageABIRevision(importPath string, resources []Resource, idx *resourceIndex) (string, error) {
	abiResources, err := packageABIResources(resources, idx)
	if err != nil {
		return "", err
	}
	projection := map[string]any{"import_path": importPath + "/scenerycontract", "abi_major": 1, "resources": abiResources}
	b, err := MarshalCanonical(projection)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte("scenery.package-contract-abi-revision\x00"), b...))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func packageABIResources(resources []Resource, idx *resourceIndex) ([]map[string]any, error) {
	byAddress := idx.byAddress
	neededTypes := map[string]bool{}
	var projected []map[string]any
	module := ""
	if len(resources) > 0 {
		module = resources[0].Module
	}
	for _, resource := range resources {
		switch resource.Kind {
		case "scenery.service":
			dependencies, err := compiler.ServiceGoDependencies(idx.byAddress, resource)
			if err != nil {
				return nil, err
			}
			dependencyProjection := make([]map[string]any, 0, len(dependencies))
			for _, dependency := range dependencies {
				dependencyProjection = append(dependencyProjection, map[string]any{"name": dependency.Name, "go_type": dependency.GoType, "capability_abi": dependency.CapabilityABI})
			}
			clients, err := serviceGoClients(idx, resource)
			if err != nil {
				return nil, err
			}
			clientProjection := make([]map[string]any, 0, len(clients))
			for _, client := range clients {
				clientProjection = append(clientProjection, map[string]any{"name": client.Name, "operation": client.Operation.Name, "input": normalizePackageABIValue(client.Operation.Spec["input"], client.Operation.Module, idx), "result": normalizePackageABIValue(client.Operation.Spec["result"], client.Operation.Module, idx), "error": normalizePackageABIValue(client.Operation.Spec["error"], client.Operation.Module, idx), "delivery": client.Delivery})
			}
			serviceABI := map[string]any{
				"kind": "service", "name": resource.Name, "implementation": resource.Spec["implementation"],
				"lifecycle": resource.Spec["lifecycle"], "dependencies": dependencyProjection,
				"config_shape": normalizePackageABIValue(serviceConfigShape(resource), resource.Module, idx), "clients": clientProjection,
			}
			if publishers := serviceEventPublishers(byAddress, resource); len(publishers) > 0 {
				publisherABI := make([]map[string]any, 0, len(publishers))
				for _, publisher := range publishers {
					payload := publisher.Event.Spec["payload"]
					publisherABI = append(publisherABI, map[string]any{"name": publisher.Name, "payload": normalizePackageABIValue(payload, publisher.Event.Module, idx)})
					collectABITypeReferences(payload, publisher.Event.Module, byAddress, neededTypes)
				}
				serviceABI["publishers"] = publisherABI
			}
			projected = append(projected, serviceABI)
			for _, field := range namedChildren(resource.Spec, "config_schema") {
				collectABITypeReferences(field["type"], resource.Module, byAddress, neededTypes)
			}
			for _, client := range clients {
				collectABITypeReferences(client.Operation.Spec["input"], client.Operation.Module, byAddress, neededTypes)
				for _, childKind := range []string{"result", "error"} {
					for _, child := range namedChildren(client.Operation.Spec, childKind) {
						collectABITypeReferences(child["type"], client.Operation.Module, byAddress, neededTypes)
					}
				}
			}
		case "scenery.operation":
			collectABITypeReferences(resource.Spec["input"], resource.Module, byAddress, neededTypes)
			for _, childKind := range []string{"result", "error"} {
				for _, child := range namedChildren(resource.Spec, childKind) {
					collectABITypeReferences(child["type"], resource.Module, byAddress, neededTypes)
				}
			}
			projected = append(projected, map[string]any{
				"kind": "operation", "name": resource.Name, "input": normalizePackageABIValue(resource.Spec["input"], resource.Module, idx), "handler": resource.Spec["handler"],
				"result": normalizePackageABIValue(resource.Spec["result"], resource.Module, idx), "error": normalizePackageABIValue(resource.Spec["error"], resource.Module, idx),
			})
		}
	}
	for _, resource := range idx.moduleDecls(module) {
		if exports, ok := resource.Spec["exports"].(map[string]any); ok {
			for _, value := range exports {
				collectABITypeReferences(value, module, byAddress, neededTypes)
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for address := range neededTypes {
			resource, ok := byAddress[address]
			if !ok {
				continue
			}
			for _, childKind := range []string{"field", "variant"} {
				for _, child := range namedChildren(resource.Spec, childKind) {
					before := len(neededTypes)
					collectABITypeReferences(child["type"], resource.Module, byAddress, neededTypes)
					changed = changed || len(neededTypes) != before
				}
			}
		}
	}
	for address := range neededTypes {
		resource, ok := byAddress[address]
		if !ok {
			continue
		}
		projection := map[string]any{"kind": strings.TrimPrefix(resource.Kind, "scenery."), "name": resource.Name, "spec": normalizePackageABIValue(resource.Spec, resource.Module, idx)}
		if resource.Module != module {
			projection["package_type_identity"] = packageABITypeIdentity(resource, idx)
		}
		projected = append(projected, projection)
	}
	sort.Slice(projected, func(i, j int) bool {
		left := fmt.Sprint(projected[i]["kind"]) + "/" + fmt.Sprint(projected[i]["name"]) + "/" + fmt.Sprint(projected[i]["package_type_identity"])
		right := fmt.Sprint(projected[j]["kind"]) + "/" + fmt.Sprint(projected[j]["name"]) + "/" + fmt.Sprint(projected[j]["package_type_identity"])
		return left < right
	})
	return projected, nil
}

func collectABITypeReferences(value any, module string, resources map[string]Resource, result map[string]bool) {
	for _, reference := range typeReferences(value) {
		address := reference
		if !strings.Contains(reference, "/") {
			parts := strings.Split(reference, ".")
			switch {
			case len(parts) == 4 && parts[0] == "module" && (parts[2] == "record" || parts[2] == "enum" || parts[2] == "union"):
				address = resourceAddress(parts[1], parts[2], parts[3])
			case len(parts) == 2 && (parts[0] == "record" || parts[0] == "enum" || parts[0] == "union"):
				local := resourceAddress(module, parts[0], parts[1])
				if _, ok := resources[local]; ok {
					address = local
				} else if _, ok := resources[resourceAddress("app", parts[0], parts[1])]; ok {
					address = resourceAddress("app", parts[0], parts[1])
				} else {
					address = local
				}
			default:
				continue
			}
		}
		if resource, ok := resources[address]; ok && isNamedContractType(resource) {
			result[address] = true
		}
	}
}

func typeReferences(value any) []string {
	if reference := refString(value); reference != "" {
		return []string{reference}
	}
	expression, _ := value.(map[string]any)
	raw, _ := expression["$expression"].(string)
	if raw == "" {
		return nil
	}
	return typeExpressionNames(raw)
}

func serviceConfigShape(service Resource) any {
	if schema := namedChildren(service.Spec, "config_schema"); len(schema) > 0 {
		return schema
	}
	config, _ := service.Spec["config"].(map[string]any)
	if len(config) == 0 {
		return nil
	}
	keys := make([]string, 0, len(config))
	for key := range config {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
