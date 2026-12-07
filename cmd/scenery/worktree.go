package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/harnessevidence"
)

const worktreeListKind = "scenery.worktree.list"
const worktreeCreateKind = "scenery.worktree.create"
const worktreeRemoveKind = "scenery.worktree.remove"

type worktreeOptions struct {
	Command          string
	Name             string
	AppRoot          string
	From             string
	PrepareDB        bool
	Preset           string
	JSON             bool
	Yes              bool
	ExpectedRevision string
}

type worktreeRecord struct {
	Path   string `json:"path"`
	Branch string `json:"branch,omitempty"`
	Head   string `json:"head,omitempty"`
	Bare   bool   `json:"bare,omitempty"`
}

type worktreeCreateResult struct {
	cliPayloadIdentity
	OK          bool   `json:"ok"`
	Name        string `json:"name"`
	Path        string `json:"path"`
	Branch      string `json:"branch"`
	From        string `json:"from,omitempty"`
	NextCommand string `json:"next_command"`
	// Inputs lists the declared Git-ignored inputs the new checkout received.
	Inputs   []worktreePreparedInput   `json:"inputs,omitempty"`
	Database *worktreePreparedDatabase `json:"database,omitempty"`
	Preset   string                    `json:"preset,omitempty"`
	Message  string                    `json:"message,omitempty"`
}

type worktreeListResult struct {
	cliPayloadIdentity
	OK        bool             `json:"ok"`
	AppRoot   string           `json:"app_root"`
	Worktrees []worktreeRecord `json:"worktrees"`
}

type worktreeRemoveResult struct {
	cliPayloadIdentity
	OK      bool   `json:"ok"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Message string `json:"message,omitempty"`
}

func worktreeCommand(args []string) error {
	return runWorktreeCommand(context.Background(), os.Stdout, args)
}

func runWorktreeCommand(ctx context.Context, stdout io.Writer, args []string) error {
	return runWorktreeCommandWithGit(ctx, stdout, args, runGitCommand, listGitWorktrees)
}

func runWorktreeCommandWithGit(ctx context.Context, stdout io.Writer, args []string, runGit func(context.Context, ...string) error, listWorktrees func(context.Context, string) ([]worktreeRecord, error)) error {
	opts, err := parseWorktreeArgs(args)
	if err != nil {
		return err
	}
	switch opts.Command {
	case "create":
		return runWorktreeCreateWithGit(ctx, stdout, opts, runGit)
	case "list":
		return runWorktreeListWithGit(ctx, stdout, opts, listWorktrees)
	case "remove":
		return runWorktreeRemoveWithGit(ctx, stdout, opts, listWorktrees, runGit)
	case "upgrade":
		return runWorktreeUpgrade(ctx, stdout, opts)
	default:
		return usageErrorf("unknown worktree command %q", opts.Command)
	}
}

func parseWorktreeArgs(args []string) (worktreeOptions, error) {
	opts := worktreeOptions{}
	flags := newCLIFlagSet("worktree")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	flags.StringVar(&opts.From, "from", "", "")
	flags.BoolVar(&opts.PrepareDB, "prepare-db", false, "")
	flags.StringVar(&opts.Preset, "preset", "", "")
	flags.BoolVar(&opts.Yes, "yes", false, "")
	flags.StringVar(&opts.ExpectedRevision, "expect-revision", "", "")
	registerJSONOutput(flags, &opts.JSON)
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return worktreeOptions{}, err
	}
	if len(positionals) == 0 {
		return worktreeOptions{}, usageErrorf("usage: scenery worktree create|list|remove|upgrade")
	}
	opts.Command = positionals[0]
	if len(positionals) > 1 {
		opts.Name = positionals[1]
	}
	if len(positionals) > 2 {
		return worktreeOptions{}, usageErrorf("unexpected argument %q", positionals[2])
	}
	switch opts.Command {
	case "create", "remove":
		if strings.TrimSpace(opts.Name) == "" {
			return worktreeOptions{}, usageErrorf("scenery worktree %s requires <name>", opts.Command)
		}
	case "list":
		if opts.Name != "" {
			return worktreeOptions{}, usageErrorf("unexpected argument %q", opts.Name)
		}
	case "upgrade":
		if opts.Name != "" || opts.From != "" {
			return worktreeOptions{}, usageErrorf("scenery worktree upgrade accepts --app-root, not a Git worktree name or --from")
		}
		if opts.Yes != (opts.ExpectedRevision != "") {
			return worktreeOptions{}, usageErrorf("scenery worktree upgrade applies only with both --yes and --expect-revision; omit both to preview")
		}
	default:
		return worktreeOptions{}, usageErrorf("unknown worktree command %q", opts.Command)
	}
	if opts.Command != "upgrade" && (opts.Yes || opts.ExpectedRevision != "") {
		return worktreeOptions{}, usageErrorf("--yes and --expect-revision belong only to scenery worktree upgrade")
	}
	if opts.Command != "create" && (opts.PrepareDB || strings.TrimSpace(opts.Preset) != "") {
		return worktreeOptions{}, usageErrorf("--prepare-db and --preset belong only to scenery worktree create")
	}
	return opts, nil
}

func runWorktreeCreateWithGit(ctx context.Context, stdout io.Writer, opts worktreeOptions, runGit func(context.Context, ...string) error) error {
	appRoot, sourceCfg, err := discoverConfiguredApp(opts.AppRoot)
	if err != nil {
		return err
	}
	presetName := strings.TrimSpace(opts.Preset)
	var selectedPreset *appcfg.WorktreePresetConfig
	if presetName != "" {
		preset, ok := sourceCfg.Worktrees.Presets[presetName]
		if !ok {
			return usageErrorf("unknown worktree preset %q", presetName)
		}
		selectedPreset = &preset
	}
	name := sanitizeWorktreeName(opts.Name)
	if name == "" {
		return usageErrorf("worktree name is empty after sanitization")
	}
	target := defaultWorktreePath(appRoot, name)
	args := []string{"-C", appRoot, "worktree", "add", "-b", name, "--", target}
	if strings.TrimSpace(opts.From) != "" {
		args = append(args, opts.From)
	}
	if err := runGit(ctx, args...); err != nil {
		return err
	}
	result := worktreeCreateResult{
		cliPayloadIdentity: newCLIPayloadIdentity(worktreeCreateKind),
		OK:                 true,
		Name:               name,
		Path:               target,
		Branch:             name,
		From:               strings.TrimSpace(opts.From),
		NextCommand:        harnessevidence.ReproCommand([]string{"scenery", "up"}, target),
	}
	result.Message = "Git worktree created."
	// The new checkout declares its own inputs; one that cannot be read yet,
	// as under a test's Git double, simply receives nothing.
	if created, err := correspondingAppRoot(gitTopLevel(ctx, appRoot), target, appRoot); err == nil && created != "" {
		if root, cfg, err := appcfg.DiscoverRoot(created); err == nil && root == created {
			if result.Inputs, err = prepareWorktreeInputs(ctx, created, appRoot, cfg, gitIgnores); err != nil {
				return err
			}
			if opts.PrepareDB || (selectedPreset != nil && selectedPreset.PrepareDB) {
				if result.Database, err = prepareWorktreeDatabase(ctx, created, cfg); err != nil {
					return err
				}
			}
			if selectedPreset != nil && strings.TrimSpace(selectedPreset.Snapshot) != "" {
				if err := applyWorktreePresetSnapshot(ctx, created, *selectedPreset); err != nil {
					return err
				}
				result.Preset = presetName
			} else if selectedPreset != nil {
				result.Preset = presetName
			}
		}
	}
	if opts.JSON {
		return writeInspectJSON(stdout, result)
	}
	_, _ = fmt.Fprintf(stdout, "created worktree %s at %s\n", name, target)
	for _, input := range result.Inputs {
		_, _ = fmt.Fprintf(stdout, "received %s\n", input.Path)
	}
	if result.Database != nil {
		_, _ = fmt.Fprintf(stdout, "database %s cloned from %s in %dms\n", result.Database.Name, result.Database.Template, result.Database.CloneMS)
	}
	if result.Preset != "" {
		_, _ = fmt.Fprintf(stdout, "applied preset %s\n", result.Preset)
	}
	_, _ = fmt.Fprintf(stdout, "next: %s\n", result.NextCommand)
	return nil
}

// applyWorktreePresetSnapshot loads a declared preset snapshot archive into a
// newly created worktree using Scenery's verified snapshot loader, bound
// strictly to the new worktree's managed database so inherited DATABASE_URL
// variables can never redirect a preset restore into an external database.
func applyWorktreePresetSnapshot(ctx context.Context, worktreeRoot string, preset appcfg.WorktreePresetConfig) error {
	snapshotPath := filepath.Join(worktreeRoot, filepath.FromSlash(strings.TrimSpace(preset.Snapshot)))
	if _, err := os.Stat(snapshotPath); err != nil {
		return preconditionErrorf("preset snapshot %q is missing in worktree %s: %v", preset.Snapshot, worktreeRoot, err)
	}
	mode := strings.TrimSpace(preset.Mode)
	if mode == "" {
		mode = "overwrite"
	}
	appRoot, cfg, err := discoverConfiguredApp(worktreeRoot)
	if err != nil {
		return err
	}
	opts := snapshotLoadOptions{
		AppRoot:                  appRoot,
		Input:                    snapshotPath,
		DB:                       preset.DB,
		Storage:                  preset.Storage,
		Mode:                     mode,
		OnConflict:               "fail",
		Yes:                      true,
		ExpectSHA256:             strings.TrimSpace(preset.ExpectSHA256),
		RequireManagedWorktreeDB: true,
	}
	_, err = loadSnapshot(ctx, appRoot, cfg, opts)
	return err
}

func runWorktreeListWithGit(ctx context.Context, stdout io.Writer, opts worktreeOptions, listWorktrees func(context.Context, string) ([]worktreeRecord, error)) error {
	appRoot, _, err := discoverConfiguredApp(opts.AppRoot)
	if err != nil {
		return err
	}
	worktrees, err := listWorktrees(ctx, appRoot)
	if err != nil {
		return err
	}
	result := worktreeListResult{
		cliPayloadIdentity: newCLIPayloadIdentity(worktreeListKind),
		OK:                 true,
		AppRoot:            appRoot,
		Worktrees:          worktrees,
	}
	if opts.JSON {
		return writeInspectJSON(stdout, result)
	}
	for _, wt := range worktrees {
		_, _ = fmt.Fprintf(stdout, "%s %s\n", wt.Path, wt.Branch)
	}
	return nil
}

func runWorktreeRemoveWithGit(ctx context.Context, stdout io.Writer, opts worktreeOptions, listWorktrees func(context.Context, string) ([]worktreeRecord, error), runGit func(context.Context, ...string) error) error {
	appRoot, _, err := discoverConfiguredApp(opts.AppRoot)
	if err != nil {
		return err
	}
	target, err := resolveExistingWorktreeTarget(ctx, appRoot, opts.Name, listWorktrees)
	if err != nil {
		return err
	}
	result := worktreeRemoveResult{
		cliPayloadIdentity: newCLIPayloadIdentity(worktreeRemoveKind),
		OK:                 true,
		Name:               sanitizeWorktreeName(opts.Name),
		Path:               target,
	}
	if err := runGit(ctx, "-C", appRoot, "worktree", "remove", target); err != nil {
		return err
	}
	result.Message = "Git worktree removed; retained managed database resources are unchanged."
	if opts.JSON {
		return writeInspectJSON(stdout, result)
	}
	_, _ = fmt.Fprintf(stdout, "removed worktree %s\n", target)
	return nil
}

func defaultWorktreePath(appRoot, name string) string {
	return filepath.Join(filepath.Dir(appRoot), filepath.Base(appRoot)+"-"+name)
}

func resolveExistingWorktreeTarget(ctx context.Context, appRoot, name string, listWorktrees func(context.Context, string) ([]worktreeRecord, error)) (string, error) {
	cleanName := sanitizeWorktreeName(name)
	if cleanName == "" {
		return "", usageErrorf("worktree name is empty after sanitization")
	}
	worktrees, err := listWorktrees(ctx, appRoot)
	if err != nil {
		return "", err
	}
	defaultPath := defaultWorktreePath(appRoot, cleanName)
	matches := make(map[string]string)
	for _, wt := range worktrees {
		path := filepath.Clean(wt.Path)
		if path == filepath.Clean(defaultPath) || wt.Branch == cleanName || filepath.Base(wt.Path) == cleanName {
			if _, exists := matches[path]; !exists {
				matches[path] = wt.Path
			}
		}
	}
	if len(matches) == 0 {
		return "", usageErrorf("git worktree %q is not registered", cleanName)
	}
	if len(matches) == 1 {
		for _, path := range matches {
			return path, nil
		}
	}
	paths := make([]string, 0, len(matches))
	for path := range matches {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return "", preconditionErrorf("git worktree %q is ambiguous; matching paths: %q", cleanName, paths)
}

func listGitWorktrees(ctx context.Context, appRoot string) ([]worktreeRecord, error) {
	output, err := gitCommandOutput(ctx, appRoot, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	return parseGitWorktrees(output), nil
}

// NUL-delimited attributes keep newlines and other path bytes inside their value.
func parseGitWorktrees(output string) []worktreeRecord {
	var result []worktreeRecord
	var current *worktreeRecord
	for field := range strings.SplitSeq(output, "\x00") {
		if field == "" {
			if current != nil {
				result = append(result, *current)
				current = nil
			}
			continue
		}
		key, value, _ := strings.Cut(field, " ")
		if key == "worktree" {
			if current != nil {
				result = append(result, *current)
			}
			current = &worktreeRecord{Path: value}
			continue
		}
		if current == nil {
			continue
		}
		switch key {
		case "HEAD":
			current.Head = value
		case "branch":
			current.Branch = strings.TrimPrefix(value, "refs/heads/")
		case "bare":
			current.Bare = true
		}
	}
	if current != nil {
		result = append(result, *current)
	}
	return result
}

func runGitCommand(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return preconditionErrorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

func gitCommandOutput(ctx context.Context, appRoot string, args ...string) (string, error) {
	all := append([]string{"-C", appRoot}, args...)
	cmd := exec.CommandContext(ctx, "git", all...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return "", preconditionErrorf("git %s: %w: %s", strings.Join(all, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(output), nil
}

func sanitizeWorktreeName(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var b strings.Builder
	dash := false
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			dash = false
			continue
		}
		if r == '-' || r == '_' || r == '.' || unicode.IsSpace(r) {
			if !dash && b.Len() > 0 {
				b.WriteByte('-')
				dash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}
