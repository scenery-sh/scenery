package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"scenery.sh/internal/compiler"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/lifecycle"
	"scenery.sh/internal/scn"
	"scenery.sh/internal/workspacetx"
)

const sqlcReceiptPath = compiler.SQLCReceiptPath

type sqlcArtifactReceipt = compiler.SQLCArtifactReceipt

type sqlcOperation struct {
	root              string
	spec              *sqlcGeneratorPlan
	config            sqlcConfigFile
	contract          *compiler.Result
	hooks             lifecycleHooks
	inputs            *compiler.InputCapture
	selections        []compiler.InputSelection
	excluded          map[string]bool
	stage             string
	tools             map[string]string
	files             map[string][]byte
	projectedSchemas  map[string][]byte
	previous          sqlcArtifactReceipt
	stdout            io.Writer
	quiet             bool
	publishedContract *compiler.Result
}

func defaultLifecycleToolIdentity(program string) (string, error) {
	path, err := exec.LookPath(program)
	if err != nil {
		return "", fmt.Errorf("capability_unavailable: lifecycle tool %s is unavailable", program)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return sqlcDigest(data), nil
}

func sqlcDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func sqlcBeforeDigest(data []byte) string {
	if data == nil {
		return workspacetx.AbsentDigest
	}
	return sqlcDigest(data)
}

func sqlcOutputRoots(config sqlcConfigFile) []string {
	return uniqueSorted(sqlcConfiguredOutputRoots(config))
}

func sqlcConfiguredOutputRoots(config sqlcConfigFile) []string {
	var roots []string
	for _, block := range config.SQL {
		if block.Gen.Go.Out != "" {
			roots = append(roots, filepath.ToSlash(filepath.Clean(block.Gen.Go.Out)))
		}
		if block.Gen.JSON.Out != "" {
			roots = append(roots, filepath.ToSlash(filepath.Clean(block.Gen.JSON.Out)))
		}
		for _, plugin := range block.Codegen {
			if plugin.Out != "" {
				roots = append(roots, filepath.ToSlash(filepath.Clean(plugin.Out)))
			}
		}
	}
	return roots
}

func validateSQLCCodegenRoots(config sqlcConfigFile) error {
	roots := sqlcConfiguredOutputRoots(config)
	for i, root := range roots {
		for _, previous := range roots[:i] {
			if sqlcPathInRoots(root, []string{previous}) || sqlcPathInRoots(previous, []string{root}) {
				return fmt.Errorf("invalid_request: overlapping SQLC output roots %s and %s", previous, root)
			}
		}
	}
	return nil
}

func selectedSQLCPlugins(config sqlcConfigFile) []sqlcPlugin {
	selected := map[string]bool{}
	for _, block := range config.SQL {
		for _, codegen := range block.Codegen {
			selected[codegen.Plugin] = true
		}
	}
	var plugins []sqlcPlugin
	for _, plugin := range config.Plugins {
		if selected[plugin.Name] {
			plugins = append(plugins, plugin)
		}
	}
	return plugins
}

func newSQLCOperation(root string, spec *sqlcGeneratorPlan, hooks lifecycleHooks, stdout io.Writer, quiet bool) (*sqlcOperation, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	contract := spec.Contract
	if contract == nil {
		contract, err = compiler.Compile(root)
		if err != nil {
			return nil, err
		}
		spec.Contract = contract
	}
	if !contract.Valid() {
		return nil, fmt.Errorf("failed_precondition: current application contract is invalid")
	}
	var config sqlcConfigFile
	if spec.SynthesizedConfig {
		config = spec.Config
	} else {
		configPath := filepath.Join(root, filepath.FromSlash(firstNonEmpty(spec.ConfigPath, "sqlc.yaml")))
		var data []byte
		config, data, err = readSQLCConfigBytes(configPath)
		if err != nil {
			return nil, err
		}
		resolveSQLCConfigReferences(&config, firstNonEmpty(spec.ConfigPath, "sqlc.yaml"))
		if len(spec.ConfigBytes) > 0 && !bytes.Equal(data, spec.ConfigBytes) {
			return nil, fmt.Errorf("revision_conflict: SQLC configuration changed after planning; retry generation")
		}
		if len(spec.ConfigBytes) == 0 {
			spec.ConfigBytes = bytes.Clone(data)
		}
		spec.Config = config
	}
	if err := validateSQLCOutputRoots(contract, config, spec); err != nil {
		return nil, err
	}
	op := &sqlcOperation{root: root, spec: spec, config: config, contract: contract, hooks: hooks.withDefaults(), tools: map[string]string{}, files: map[string][]byte{}, projectedSchemas: map[string][]byte{}, excluded: map[string]bool{}, stdout: stdout, quiet: quiet}
	previous, err := compiler.ReadSQLCArtifactReceipt(root)
	if err != nil {
		return nil, err
	}
	op.previous = previous
	return op, nil
}

func safeSQLCRelative(path string) bool {
	return path != "" && path != "." && !filepath.IsAbs(path) && filepath.ToSlash(filepath.Clean(path)) == path && path != ".." && !strings.HasPrefix(path, "../") && !strings.HasPrefix(path, ".scenery/") && !strings.Contains(path, "\\")
}
func sqlcPathInRoots(path string, roots []string) bool {
	for _, root := range roots {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
}

func (op *sqlcOperation) capture(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	snapshot, err := readSQLCInputSnapshot(op.root, op.spec)
	if err != nil {
		return err
	}
	inputs := snapshot.capture
	if op.spec.InputRevision != "" && op.spec.InputRevision != inputs.Digest {
		return fmt.Errorf("revision_conflict: SQLC inputs changed after planning; retry generation")
	}
	op.selections, op.excluded = snapshot.selections, snapshot.excluded
	op.inputs = inputs
	op.spec.InputSnapshot = snapshot
	op.spec.InputRevision = inputs.Digest
	configPath := filepath.ToSlash(filepath.Clean(firstNonEmpty(op.spec.ConfigPath, "sqlc.yaml")))
	if !op.spec.SynthesizedConfig {
		if len(op.spec.ConfigBytes) > 0 && !bytes.Equal(inputs.Files[configPath], op.spec.ConfigBytes) {
			return fmt.Errorf("revision_conflict: SQLC configuration changed after planning; retry generation")
		}
		data, err := os.ReadFile(filepath.Join(op.root, filepath.FromSlash(configPath)))
		if err != nil {
			return err
		}
		if !bytes.Equal(data, inputs.Files[configPath]) {
			return fmt.Errorf("revision_conflict: SQLC configuration changed while capturing inputs")
		}
	}
	programs := []string{"sqlc"}
	for _, plugin := range selectedSQLCPlugins(op.config) {
		if plugin.Process.Cmd != "" && plugin.Process.LocalPath == "" {
			programs = append(programs, plugin.Process.Cmd)
		}
	}
	for _, program := range uniqueSorted(programs) {
		digest, err := op.hooks.toolIdentity(program)
		if err != nil {
			return err
		}
		op.tools[program] = digest
	}
	stageRoot := filepath.Join(op.root, ".scenery", "staging")
	if err := scn.RejectPathSymlinks(op.root, stageRoot); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(stageRoot, 0o700); err != nil {
		return err
	}
	op.stage, err = os.MkdirTemp(stageRoot, "sqlc-")
	if err != nil {
		return err
	}
	for _, directory := range inputs.Directories {
		if err := os.MkdirAll(filepath.Join(op.stage, filepath.FromSlash(directory)), 0o755); err != nil {
			return err
		}
	}
	for relative, data := range inputs.Files {
		if err := op.writeStage(relative, data); err != nil {
			return err
		}
	}
	if op.spec.SynthesizedConfig {
		if err := op.writeStage(configPath, op.spec.ConfigBytes); err != nil {
			return err
		}
	}
	for _, plugin := range selectedSQLCPlugins(op.config) {
		if plugin.Process.LocalPath != "" {
			if err := os.Chmod(filepath.Join(op.stage, filepath.FromSlash(plugin.Process.LocalPath)), 0o755); err != nil {
				return err
			}
		}
	}
	return op.verify(false)
}

func (op *sqlcOperation) writeStage(relative string, data []byte) error {
	if !safeSQLCRelative(filepath.ToSlash(filepath.Clean(relative))) {
		return fmt.Errorf("invalid_request: unsafe SQLC stage path %s", relative)
	}
	path := filepath.Join(op.stage, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func renderProjectedMigrationSchema(migDir string, capturedFiles map[string][]byte) ([]byte, error) {
	var paths []string
	for rel := range capturedFiles {
		if filepath.ToSlash(filepath.Dir(rel)) == migDir && strings.HasSuffix(rel, ".sql") {
			paths = append(paths, rel)
		}
	}
	slices.Sort(paths)
	if len(paths) == 0 {
		return nil, fmt.Errorf("failed_precondition: migration directory %s contains no .sql files", migDir)
	}
	var out strings.Builder
	out.WriteString("-- GENERATED by scenery generate sqlc: do not edit.\n")
	for index, rel := range paths {
		base := filepath.Base(rel)
		wantPrefix := fmt.Sprintf("%04d", index+1)
		if !strings.HasPrefix(base, wantPrefix+"_") && !strings.HasPrefix(base, wantPrefix+"-") {
			return nil, fmt.Errorf("failed_precondition: non-contiguous migration sequence in %s: expected %s_* or %s-*, found %s", migDir, wantPrefix, wantPrefix, base)
		}
		body := strings.TrimRight(string(capturedFiles[rel]), " \t\r\n")
		out.WriteString("\n-- ")
		out.WriteString(rel)
		out.WriteString("\n")
		out.WriteString(body)
		out.WriteString("\n")
		if body != "" && !sqlEndsWithStatementTerminator(body) {
			out.WriteString(";\n")
		}
	}
	return []byte(out.String()), nil
}

func sqlEndsWithStatementTerminator(sqlText string) bool {
	var lastCodeByte byte
	n := len(sqlText)
	for i := 0; i < n; {
		ch := sqlText[i]
		// Line comment: -- ...\n
		if ch == '-' && i+1 < n && sqlText[i+1] == '-' {
			i += 2
			for i < n && sqlText[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment (PostgreSQL allows nesting): /* ... */
		if ch == '/' && i+1 < n && sqlText[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if sqlText[i] == '/' && i+1 < n && sqlText[i+1] == '*' {
					depth++
					i += 2
				} else if sqlText[i] == '*' && i+1 < n && sqlText[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			continue
		}
		// PostgreSQL escape string literal: E'...' (supports \' and '' escapes)
		if (ch == 'e' || ch == 'E') && i+1 < n && sqlText[i+1] == '\'' && (i == 0 || !isSQLIdentChar(sqlText[i-1])) {
			lastCodeByte = '\''
			i += 2
			for i < n {
				if sqlText[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if sqlText[i] == '\'' {
					i++
					if i < n && sqlText[i] == '\'' {
						i++
						continue
					}
					break
				}
				i++
			}
			continue
		}
		// Single-quoted string literal: '...' (with '' escapes)
		if ch == '\'' {
			lastCodeByte = ch
			i++
			for i < n {
				if sqlText[i] == '\'' {
					i++
					if i < n && sqlText[i] == '\'' {
						i++
						continue
					}
					break
				}
				i++
			}
			continue
		}
		// Double-quoted identifier: "..." (with "" escapes)
		if ch == '"' {
			lastCodeByte = ch
			i++
			for i < n {
				if sqlText[i] == '"' {
					i++
					if i < n && sqlText[i] == '"' {
						i++
						continue
					}
					break
				}
				i++
			}
			continue
		}
		// Dollar-quoted string literal: $tag$...$tag$
		if ch == '$' {
			if tag, ok := sqlDollarQuoteTag(sqlText[i:]); ok {
				lastCodeByte = '$'
				i += len(tag)
				if end := strings.Index(sqlText[i:], tag); end >= 0 {
					i += end + len(tag)
				} else {
					i = n
				}
				continue
			}
		}
		if ch != ' ' && ch != '\t' && ch != '\r' && ch != '\n' {
			lastCodeByte = ch
		}
		i++
	}
	return lastCodeByte == 0 || lastCodeByte == ';'
}

func isSQLIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$'
}

func sqlDollarQuoteTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '$' {
			return s[:i+1], true
		}
		isIdent := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (i > 1 && c >= '0' && c <= '9')
		if !isIdent {
			return "", false
		}
	}
	return "", false
}

func (op *sqlcOperation) renderSQLC(ctx context.Context) error {
	if len(op.spec.MigrationSchemas) > 0 {
		schemaPaths := make([]string, 0, len(op.spec.MigrationSchemas))
		for schemaPath := range op.spec.MigrationSchemas {
			schemaPaths = append(schemaPaths, schemaPath)
		}
		slices.Sort(schemaPaths)
		outputRoots := sqlcOutputRoots(op.config)
		for _, schemaPath := range schemaPaths {
			migDir := op.spec.MigrationSchemas[schemaPath]
			rendered, err := renderProjectedMigrationSchema(migDir, op.inputs.Files)
			if err != nil {
				return err
			}
			if err := op.writeStage(schemaPath, rendered); err != nil {
				return err
			}
			op.projectedSchemas[schemaPath] = rendered
			if sqlcPathInRoots(schemaPath, outputRoots) {
				op.files[schemaPath] = rendered
			}
		}
	}
	configPath := filepath.FromSlash(firstNonEmpty(op.spec.ConfigPath, "sqlc.yaml"))
	args := []string{"generate"}
	if name := filepath.Base(configPath); name != "sqlc.yaml" {
		args = append(args, "-f", name)
	}
	if err := op.hooks.runExec(ctx, lifecycleExecRequest{Dir: filepath.Join(op.stage, filepath.Dir(configPath)), Env: envpolicy.Environ(), Program: "sqlc", Args: args, Stdout: os.Stderr, Stderr: os.Stderr}); err != nil {
		return err
	}
	// SQLC may not mutate captured authored inputs or its schema producer's bytes.
	for relative, expected := range op.inputs.Files {
		data, err := os.ReadFile(filepath.Join(op.stage, filepath.FromSlash(relative)))
		if err != nil || !bytes.Equal(data, expected) {
			return fmt.Errorf("failed_precondition: SQLC changed a captured input %s", relative)
		}
	}
	for relative, expected := range op.projectedSchemas {
		data, err := os.ReadFile(filepath.Join(op.stage, filepath.FromSlash(relative)))
		if err != nil || !bytes.Equal(data, expected) {
			return fmt.Errorf("failed_precondition: SQLC changed a rendered schema %s", relative)
		}
	}
	for relative, expected := range op.files {
		data, err := os.ReadFile(filepath.Join(op.stage, filepath.FromSlash(relative)))
		if err != nil || !bytes.Equal(data, expected) {
			return fmt.Errorf("failed_precondition: SQLC changed a rendered schema %s", relative)
		}
	}
	var selections []compiler.InputSelection
	for _, root := range sqlcOutputRoots(op.config) {
		selections = append(selections, compiler.InputSelection{Path: root})
	}
	excluded := map[string]bool{}
	for path := range op.inputs.Files {
		excluded[path] = true
	}
	for path := range op.projectedSchemas {
		excluded[path] = true
	}
	for path := range op.files {
		excluded[path] = true
	}
	outputs, err := compiler.CaptureInputPaths(op.stage, selections, excluded)
	if err != nil {
		return err
	}
	for _, selection := range selections {
		produced := false
		for path := range outputs.Files {
			if sqlcPathInRoots(path, []string{selection.Path}) {
				produced = true
				break
			}
		}
		if !produced {
			return fmt.Errorf("failed_precondition: SQLC produced no code output in declared root %s", selection.Path)
		}
	}
	for path, data := range outputs.Files {
		op.files[path] = data
	}
	return nil
}

func (op *sqlcOperation) verify(owner bool) error {
	verify := compiler.SnapshotUnchanged
	if owner {
		verify = compiler.SnapshotUnchangedDuringChangeTransaction
	}
	unchanged, err := verify(op.contract)
	if err != nil {
		return err
	}
	if !unchanged {
		return fmt.Errorf("revision_conflict: application changed during SQLC generation; retry generation")
	}
	selections := slices.Clone(op.selections)
	for i := range selections {
		selections[i].Required = false
	}
	current, err := compiler.CaptureInputPaths(op.root, selections, op.excluded)
	if err != nil {
		return err
	}
	if current.Digest != op.inputs.Digest {
		return fmt.Errorf("revision_conflict: SQLC inputs changed during generation; retry generation")
	}
	if err := validateSQLCPluginExecutables(op.root, op.config, true); err != nil {
		return err
	}
	for program, digest := range op.tools {
		current, err := op.hooks.toolIdentity(program)
		if err != nil {
			return err
		}
		if current != digest {
			return fmt.Errorf("revision_conflict: lifecycle tool %s changed during generation", program)
		}
	}
	return nil
}

func (op *sqlcOperation) publish(ctx context.Context) error {
	err := workspacetx.PublishContext(ctx, op.root, op.publicationFiles)
	if err == nil {
		op.spec.Contract = op.publishedContract
	}
	return err
}

// publicationFiles verifies ownership under the transaction owner and binds
// every published or retired output to the exact bytes just verified.
func (op *sqlcOperation) publicationFiles() ([]workspacetx.File, error) {
	managed, err := compiler.ManagedGeneratedRoots(op.contract)
	if err != nil {
		return nil, err
	}
	roots := uniqueSorted(sqlcOutputRoots(op.config))
	if err := op.verify(true); err != nil {
		return nil, err
	}
	current, err := compiler.ReadSQLCArtifactReceipt(op.root)
	if err != nil {
		return nil, err
	}
	original, _ := json.Marshal(op.previous)
	observed, _ := json.Marshal(current)
	if !bytes.Equal(original, observed) {
		return nil, fmt.Errorf("revision_conflict: SQLC output ownership changed during generation; retry generation")
	}
	known, err := compiler.GeneratedPaths(op.root)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(op.files))
	for path := range op.files {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	receipt := sqlcArtifactReceipt{Kind: "scenery.sqlc-generated", SchemaRevision: compiler.SQLCReceiptSchemaRevision(), Owner: op.root, InputRevision: op.inputs.Digest, Tools: op.tools, Roots: roots, Files: map[string]string{}}
	var changes []workspacetx.File
	for _, relative := range paths {
		if !safeSQLCRelative(relative) || !sqlcPathInRoots(relative, roots) {
			return nil, fmt.Errorf("failed_precondition: unsafe SQLC output %s", relative)
		}
		data := op.files[relative]
		before, err := readSQLCOwnedPath(op.root, relative)
		if err != nil {
			return nil, err
		}
		old, owned := current.Files[relative]
		if known[relative] && !owned {
			return nil, fmt.Errorf("failed_precondition: SQLC output %s belongs to another producer", relative)
		}
		if before != nil && !bytes.Equal(before, data) && (!owned || sqlcDigest(before) != old) {
			return nil, fmt.Errorf("failed_precondition: SQLC output %s has no matching ownership digest", relative)
		}
		receipt.Files[relative] = sqlcDigest(data)
		changes = append(changes, workspacetx.File{Path: relative, Bytes: data, ExpectedBeforeDigest: sqlcBeforeDigest(before)})
	}
	retired := make([]string, 0)
	for relative := range current.Files {
		if _, keep := op.files[relative]; !keep && sqlcPathInRoots(relative, managed) {
			retired = append(retired, relative)
		}
	}
	slices.Sort(retired)
	for _, relative := range retired {
		before, err := readSQLCOwnedPath(op.root, relative)
		if err != nil {
			return nil, err
		}
		if before == nil {
			continue
		}
		if sqlcDigest(before) != current.Files[relative] {
			return nil, fmt.Errorf("failed_precondition: retired SQLC output %s was modified", relative)
		}
		changes = append(changes, workspacetx.File{Path: relative, Remove: true, ExpectedBeforeDigest: sqlcDigest(before)})
	}
	data, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')
	beforeReceipt, err := readSQLCOwnedPath(op.root, sqlcReceiptPath)
	if err != nil {
		return nil, err
	}
	changes = append(changes, workspacetx.File{Path: sqlcReceiptPath, Bytes: data, ExpectedBeforeDigest: sqlcBeforeDigest(beforeReceipt)})
	// Capture the response revision under the publication owner, using the
	// membership this receipt establishes. Newly adopted identical outputs
	// must not remain authored inputs in the post-publication snapshot.
	for path := range receipt.Files {
		known[path] = true
	}
	inputs, err := compiler.WorkspaceRevisionInputsWithGenerated(op.contract, known)
	if err != nil {
		return nil, err
	}
	captured := make(map[string][]byte, len(inputs))
	for _, input := range inputs {
		if !input.Present {
			continue
		}
		contents, err := os.ReadFile(filepath.Join(op.root, filepath.FromSlash(input.Path)))
		if err != nil {
			return nil, err
		}
		captured[input.Path] = contents
	}
	updated := *op.contract
	if err := compiler.BindCapturedWorkspaceRevision(&updated, captured); err != nil {
		return nil, err
	}
	// Reject edits during reclassification rather than assigning their bytes
	// to the already-rendered source snapshot.
	if err := op.verify(true); err != nil {
		return nil, err
	}
	op.publishedContract = &updated
	return changes, nil
}

func readSQLCOwnedPath(root, relative string) ([]byte, error) {
	path := filepath.Join(root, filepath.FromSlash(relative))
	if err := scn.RejectPathSymlinks(root, path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("failed_precondition: SQLC output is not regular: %s", relative)
	}
	return os.ReadFile(path)
}

func sqlcLifecycleNodes(spec *sqlcGeneratorPlan, op *sqlcOperation) []lifecycle.Node {
	inputs := lifecycle.Reference{Name: "sqlc.inputs", Kind: "input_set", Ownership: lifecycle.Private, Digest: spec.InputRevision}
	config := lifecycle.Reference{Name: "sqlc.config", Kind: "source", Path: filepath.ToSlash(filepath.Clean(firstNonEmpty(spec.ConfigPath, "sqlc.yaml"))), Digest: sqlcDigest(spec.ConfigBytes)}
	nodes := []lifecycle.Node{{ID: "sqlc.source.capture", Kind: "source_capture", Cache: lifecycle.CurrentValidation, Effects: []lifecycle.Capability{lifecycle.ReadSource, lifecycle.WriteCache}, Inputs: []lifecycle.Reference{config}, Outputs: []lifecycle.Reference{inputs}}}
	dependencies := []lifecycle.ID{"sqlc.source.capture"}
	refs := []lifecycle.Reference{{Name: "sqlc.inputs", Kind: "input_set", Producer: "sqlc.source.capture"}}
	outputs := []lifecycle.Reference{{Name: "sqlc.files", Kind: "artifact_set", Ownership: lifecycle.Managed}}
	// Schema and code producers share one artifact-set publication owner.
	for index, output := range sqlcOutputRoots(spec.Config) {
		outputs = append(outputs, lifecycle.Reference{Name: fmt.Sprintf("sqlc.files.root.%d", index), Kind: "output_root", Path: output, Ownership: lifecycle.Managed, Owner: "sqlc.artifacts.commit"})
	}
	nodes = append(nodes, lifecycle.Node{ID: "sqlc", Kind: "sqlc", Cache: lifecycle.ExternalEffect, Dependencies: dependencies, Inputs: refs, Outputs: outputs, Effects: []lifecycle.Capability{lifecycle.ReadSource, lifecycle.WriteCache, lifecycle.UseScratch}, Identity: map[string]string{"tool": "sqlc"}})
	nodes = append(nodes, lifecycle.Node{ID: "sqlc.source.validate", Kind: "source_validation", Cache: lifecycle.CurrentValidation, Dependencies: []lifecycle.ID{"sqlc"}, Inputs: []lifecycle.Reference{{Name: "sqlc.files", Kind: "artifact_set", Producer: "sqlc"}}, Effects: []lifecycle.Capability{lifecycle.ReadSource}})
	nodes = append(nodes, lifecycle.Node{ID: "sqlc.artifacts.commit", Kind: "artifact_publication", Cache: lifecycle.ExternalEffect, Dependencies: []lifecycle.ID{"sqlc.source.validate"}, Effects: []lifecycle.Capability{lifecycle.ReadSource, lifecycle.WriteCache, lifecycle.PublishArtifacts}})
	if op != nil {
		nodes[0].Action = op.capture
		nodes[len(nodes)-3].Action = op.renderSQLC
		nodes[len(nodes)-2].Action = func(context.Context) error { return op.verify(false) }
		nodes[len(nodes)-1].Action = op.publish
	}
	return nodes
}

func runSQLCLifecycle(ctx context.Context, stdout io.Writer, root string, spec *sqlcGeneratorPlan, quiet bool, hooks lifecycleHooks) (returnErr error) {
	op, err := newSQLCOperation(root, spec, hooks, stdout, quiet)
	if err != nil {
		return err
	}
	defer func() {
		if op.stage != "" {
			returnErr = errors.Join(returnErr, os.RemoveAll(op.stage))
		}
	}()
	plan, err := lifecycle.New(sqlcLifecycleNodes(spec, op))
	if err != nil {
		return err
	}
	if err := plan.Run(ctx, []lifecycle.ID{"sqlc.artifacts.commit"}, []lifecycle.Capability{lifecycle.ReadSource, lifecycle.WriteCache, lifecycle.UseScratch, lifecycle.PublishArtifacts}); err != nil {
		return err
	}
	if !quiet {
		_, err = fmt.Fprintln(stdout, "scenery: generated SQLC artifacts")
	}
	return err
}

func validateSQLCOutputRoots(contract *compiler.Result, config sqlcConfigFile, spec *sqlcGeneratorPlan) error {
	if err := validateSQLCCodegenRoots(config); err != nil {
		return err
	}
	managed, err := compiler.ManagedGeneratedRoots(contract)
	if err != nil {
		return err
	}
	for _, root := range uniqueSorted(sqlcOutputRoots(config)) {
		if !safeSQLCRelative(root) || !sqlcPathInRoots(root, managed) {
			return fmt.Errorf("failed_precondition: SQLC output %s is outside declared managed_generated_roots", root)
		}
	}
	return nil
}

func resolveSQLCConfigReferences(config *sqlcConfigFile, configPath string) {
	base := filepath.Dir(configPath)
	resolve := func(path string) string {
		if path == "" || filepath.IsAbs(path) {
			return path
		}
		return filepath.ToSlash(filepath.Clean(filepath.Join(base, path)))
	}
	for i := range config.SQL {
		block := &config.SQL[i]
		for j := range block.Schema.Values {
			block.Schema.Values[j] = resolve(block.Schema.Values[j])
		}
		for j := range block.Queries.Values {
			block.Queries.Values[j] = resolve(block.Queries.Values[j])
		}
		block.Gen.Go.Out = resolve(block.Gen.Go.Out)
		block.Gen.JSON.Out = resolve(block.Gen.JSON.Out)
		for j := range block.Codegen {
			block.Codegen[j].Out = resolve(block.Codegen[j].Out)
		}
	}
	for i := range config.Plugins {
		plugin := &config.Plugins[i]
		if !filepath.IsAbs(plugin.Process.Cmd) && strings.ContainsAny(plugin.Process.Cmd, "/\\") {
			plugin.Process.LocalPath = resolve(plugin.Process.Cmd)
		}
		if strings.HasPrefix(plugin.WASM.URL, "file://") {
			plugin.WASM.URL = "file://" + resolve(strings.TrimPrefix(plugin.WASM.URL, "file://"))
		}
	}
}
