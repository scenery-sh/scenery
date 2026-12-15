package compiler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/build"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"scenery.sh/internal/gotarget"
)

// Toolchain identity is resolved several times per command — implementation
// revisions, the build target, and Go verification each resolve it — always
// from the same declared toolchain. Resolving costs a `go env` subprocess plus
// a SHA-256 over the ~15MB go binary and ~20MB compiler, so the repeats are
// pure duplicate work.
//
// Both caches revalidate against the filesystem rather than trusting their key:
// a `scenery up` session lives for hours and a toolchain can be replaced under
// it. The digest cache keys on path+size+mtime, and the environment cache
// re-stats the go binary it resolved before reusing a hit. That makes a cache
// hit strictly more consistent than today's behavior, which can already return
// different digests for two resolutions in the same command.
var (
	goToolEnvCache        sync.Map // environment key -> *goToolEnvEntry
	executableDigestCache sync.Map // path+size+mtime -> digest string
)

type goToolEnvEntry struct {
	GOROOT       string
	CC           string
	CXX          string
	goBinaryPath string
	goBinarySize int64
	goBinaryMod  int64
}

func executableStatKey(path string, info os.FileInfo) string {
	return path + "\x00" + strconv.FormatInt(info.Size(), 10) + "\x00" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
}

// goToolchainBinaryPath is the `go` command implied by a GOROOT.
func goToolchainBinaryPath(goroot string) string {
	return filepath.Join(goroot, "bin", "go")
}

// stillCurrent reports whether the resolved go binary is unchanged since this
// entry was recorded.
func (e *goToolEnvEntry) stillCurrent() bool {
	info, err := os.Stat(e.goBinaryPath)
	if err != nil {
		return false
	}
	return info.Size() == e.goBinarySize && info.ModTime().UnixNano() == e.goBinaryMod
}

type goVerificationTarget struct {
	Resource  Resource
	Effective map[string]any
	Context   gotarget.Context
}

type GoBuildTarget struct {
	Name      string
	Address   string
	Role      string
	Effective map[string]any
	Resolved  map[string]any
	Context   gotarget.Context
}

// GoTargetSelectionError distinguishes caller selection from toolchain failures.
type GoTargetSelectionError struct {
	Name, DefaultRole string
	Available         []string
}

func (e *GoTargetSelectionError) Error() string {
	selection := fmt.Sprintf("go target %q is unavailable", e.Name)
	if e.Name == "" {
		selection = fmt.Sprintf("no go target has the default role %q", e.DefaultRole)
	}
	if len(e.Available) == 0 {
		return selection + "; declare a go_target in app.scn"
	}
	return selection + "; available targets: " + strings.Join(e.Available, ", ") + "; use --target " + e.Available[0]
}

func ResolveGoBuildTarget(result *Result, name, defaultRole string) (GoBuildTarget, error) {
	return ResolveGoBuildTargetFor(result, name, defaultRole, nil)
}

// GoPlatform is the operating system and architecture a build produces for
// instead of the build host's, as an OCI image build does for Linux.
type GoPlatform struct {
	GOOS   string
	GOARCH string
}

// ResolveGoBuildTargetFor resolves the target like ResolveGoBuildTarget.
// A non-nil platform replaces the platform of a `platform = "host"` target
// and disables its cgo; a target fixed to another platform, or one that
// requires cgo, cannot build for it.
func ResolveGoBuildTargetFor(result *Result, name, defaultRole string, platform *GoPlatform) (GoBuildTarget, error) {
	if result == nil || result.Manifest == nil {
		return GoBuildTarget{}, fmt.Errorf("valid contract is required")
	}
	targets := map[string]Resource{}
	for _, resource := range result.Manifest.Resources {
		if resource.Kind == "scenery.go-target" {
			targets[resource.Name] = resource
		}
	}
	if name == "" {
		for _, candidate := range sortedResourceNames(targets) {
			effective, err := effectiveGoTarget(targets[candidate], targets, nil)
			if err != nil {
				return GoBuildTarget{}, err
			}
			if stringValue(effective["role"]) == defaultRole {
				name = candidate
				break
			}
		}
	}
	target := targets[name]
	if target.Address == "" {
		return GoBuildTarget{}, &GoTargetSelectionError{Name: name, DefaultRole: defaultRole, Available: sortedResourceNames(targets)}
	}
	resolved, err := resolveGoVerificationTarget(result, targets, target, platform)
	if err != nil {
		return GoBuildTarget{}, err
	}
	byAddress := resourcesByAddress(result.Manifest)
	toolchain := byAddress[resolveResourceRef(target, refString(resolved.Effective["toolchain"]), "go_toolchain")]
	return GoBuildTarget{
		Name: target.Name, Address: target.Address, Role: stringValue(resolved.Effective["role"]), Effective: resolved.Effective,
		Resolved: resolvedGoTargetContext(resolved.Effective, toolchain, &resolved.Context), Context: resolved.Context,
	}, nil
}

func goVerificationTargets(result *Result) ([]goVerificationTarget, error) {
	resources := result.Manifest.Resources
	targets := map[string]Resource{}
	for _, resource := range resources {
		if resource.Kind == "scenery.go-target" {
			targets[resource.Name] = resource
		}
	}
	selected := make([]Resource, 0, len(targets))
	for _, name := range sortedResourceNames(targets) {
		target := targets[name]
		effective, err := effectiveGoTarget(target, targets, nil)
		if err != nil {
			return nil, err
		}
		verify, _ := effective["verify_by_default"].(bool)
		if verify {
			selected = append(selected, target)
		}
	}
	if len(selected) == 0 {
		for _, name := range sortedResourceNames(targets) {
			target := targets[name]
			effective, err := effectiveGoTarget(target, targets, nil)
			if err != nil {
				return nil, err
			}
			if stringValue(effective["role"]) == "development" {
				selected = append(selected, target)
				break
			}
		}
	}
	resolved := make([]goVerificationTarget, 0, len(selected))
	for _, target := range selected {
		resolvedTarget, err := resolveGoVerificationTarget(result, targets, target, nil)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, resolvedTarget)
	}
	return resolved, nil
}

// VerificationGoTargets resolves the concrete Go targets selected for default
// implementation verification, including their exact build contexts.
func VerificationGoTargets(result *Result) ([]GoBuildTarget, error) {
	targets, err := goVerificationTargets(result)
	if err != nil {
		return nil, err
	}
	byAddress := resourcesByAddress(result.Manifest)
	resolved := make([]GoBuildTarget, 0, len(targets))
	for _, target := range targets {
		toolchain := byAddress[resolveResourceRef(target.Resource, refString(target.Effective["toolchain"]), "go_toolchain")]
		resolved = append(resolved, GoBuildTarget{
			Name: target.Resource.Name, Address: target.Resource.Address, Role: stringValue(target.Effective["role"]),
			Effective: target.Effective, Resolved: resolvedGoTargetContext(target.Effective, toolchain, &target.Context), Context: target.Context,
		})
	}
	return resolved, nil
}

func resolveGoVerificationTarget(result *Result, targets map[string]Resource, target Resource, platform *GoPlatform) (goVerificationTarget, error) {
	byAddress := resourcesByAddress(result.Manifest)
	effective, err := effectiveGoTarget(target, targets, nil)
	if err != nil {
		return goVerificationTarget{}, err
	}
	module := byAddress[resolveResourceRef(target, refString(effective["module"]), "go_module")]
	toolchain := byAddress[resolveResourceRef(target, refString(effective["toolchain"]), "go_toolchain")]
	goos, goarch := stringValue(effective["goos"]), stringValue(effective["goarch"])
	if stringValue(effective["platform"]) == "host" {
		goos, goarch = runtime.GOOS, runtime.GOARCH
	}
	cgo := stringValue(effective["cgo"])
	cgoEnabled := cgo == "enabled" || cgo == "host" && build.Default.CgoEnabled
	if platform != nil {
		if stringValue(effective["platform"]) == "host" {
			goos, goarch = platform.GOOS, platform.GOARCH
		} else if goos != platform.GOOS || goarch != platform.GOARCH {
			return goVerificationTarget{}, fmt.Errorf("%s builds for %s/%s, not %s/%s", target.Address, goos, goarch, platform.GOOS, platform.GOARCH)
		}
		if cgo == "enabled" {
			return goVerificationTarget{}, fmt.Errorf("%s requires cgo, which cannot build for %s/%s", target.Address, platform.GOOS, platform.GOARCH)
		}
		cgoEnabled = false
	}
	architecture, _, err := goArchitectureContext(goarch, stringValues(effective["architecture_features"]))
	if err != nil {
		return goVerificationTarget{}, fmt.Errorf("%s: %w", target.Address, err)
	}
	context := gotarget.Context{
		ModuleRoot:       filepath.Join(result.Root, filepath.FromSlash(stringValue(module.Spec["root"]))),
		Patterns:         stringValues(effective["packages"]),
		ToolchainVersion: strings.TrimPrefix(stringValue(toolchain.Spec["version"]), "go"),
		GOOS:             goos,
		GOARCH:           goarch,
		CGOEnabled:       cgoEnabled,
		Experiments:      stringValues(toolchain.Spec["experiments"]),
		BuildTags:        stringValues(effective["build_tags"]),
		BuildFlags:       stringValues(effective["go_flags"]),
		ArchitectureEnv:  architecture,
	}
	if err := resolveGoToolIdentities(&context); err != nil {
		return goVerificationTarget{}, fmt.Errorf("%s: %w", target.Address, err)
	}
	return goVerificationTarget{Resource: target, Effective: effective, Context: context}, nil
}

func resolveGoToolIdentities(target *gotarget.Context) error {
	if target == nil {
		return fmt.Errorf("go target context is required")
	}
	environment, err := resolveGoToolEnvironment(target)
	if err != nil {
		return err
	}
	goBinary := goToolchainBinaryPath(environment.GOROOT)
	compiler := filepath.Join(environment.GOROOT, "pkg", "tool", runtime.GOOS+"_"+runtime.GOARCH, "compile")
	var compilerDigest, compilerPath string
	var compilerErr error
	var wg sync.WaitGroup
	wg.Go(func() { compilerDigest, compilerPath, compilerErr = digestExecutable(compiler) })
	goDigest, goPath, err := digestExecutable(goBinary)
	wg.Wait()
	if err != nil {
		return fmt.Errorf("resolve selected Go command: %w", err)
	}
	if compilerErr != nil {
		return fmt.Errorf("resolve selected Go compiler: %w", compilerErr)
	}
	identityBytes := []byte(goDigest + "\x00" + compilerDigest)
	identityDigest := sha256.Sum256(identityBytes)
	target.ToolchainIdentity = map[string]string{
		"identity": "go" + strings.TrimPrefix(target.ToolchainVersion, "go") + "/" + runtime.GOOS + "/" + runtime.GOARCH,
		"digest":   "sha256:" + hex.EncodeToString(identityDigest[:]), "go_command": goPath, "go_command_digest": goDigest,
		"compiler": compilerPath, "compiler_digest": compilerDigest,
	}
	if !target.CGOEnabled {
		return nil
	}
	target.NativeToolEnv = map[string]string{"PKG_CONFIG": filepath.Join(environment.GOROOT, ".scenery-pkg-config-disabled")}
	for _, candidate := range []struct{ name, command string }{{"cc", environment.CC}, {"cxx", environment.CXX}} {
		path, err := exec.LookPath(candidate.command)
		if err != nil {
			return fmt.Errorf("resolve declared-target %s command %q: %w", candidate.name, candidate.command, err)
		}
		digest, resolved, err := digestExecutable(path)
		if err != nil {
			return fmt.Errorf("resolve declared-target %s command: %w", candidate.name, err)
		}
		environmentName := map[string]string{"cc": "CC", "cxx": "CXX"}[candidate.name]
		target.NativeToolEnv[environmentName] = resolved
		target.NativeToolIdentities = append(target.NativeToolIdentities, map[string]string{"name": candidate.name, "path": resolved, "digest": digest})
	}
	return nil
}

// resolveGoToolEnvironment returns GOROOT/CC/CXX for the target's hermetic
// environment, reusing a previous resolution when the resolved go binary is
// unchanged. Failures are never cached, so a transient error does not stick.
func resolveGoToolEnvironment(target *gotarget.Context) (*goToolEnvEntry, error) {
	targetEnvironment := gotarget.Environment(*target)
	key := strings.Join(targetEnvironment, "\x00")
	if cached, ok := goToolEnvCache.Load(key); ok {
		if entry, valid := cached.(*goToolEnvEntry); valid && entry.stillCurrent() {
			return entry, nil
		}
		goToolEnvCache.Delete(key)
	}
	command := exec.Command("go", "env", "-json", "GOROOT", "CC", "CXX")
	command.Env = targetEnvironment
	output, err := command.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("resolve declared Go toolchain: %w: %s", err, strings.TrimSpace(string(output)))
	}
	var decoded struct {
		GOROOT string
		CC     string
		CXX    string
	}
	if err := json.Unmarshal(output, &decoded); err != nil || decoded.GOROOT == "" {
		return nil, fmt.Errorf("resolve declared Go toolchain metadata")
	}
	entry := &goToolEnvEntry{GOROOT: decoded.GOROOT, CC: decoded.CC, CXX: decoded.CXX}
	entry.goBinaryPath = goToolchainBinaryPath(decoded.GOROOT)
	if info, statErr := os.Stat(entry.goBinaryPath); statErr == nil {
		entry.goBinarySize, entry.goBinaryMod = info.Size(), info.ModTime().UnixNano()
		goToolEnvCache.Store(key, entry)
	}
	return entry, nil
}

func digestExecutable(path string) (string, string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("%s is not a regular file", resolved)
	}
	// The stat above already establishes identity, so keying on it is free and
	// a replaced binary invalidates itself.
	key := executableStatKey(resolved, info)
	if cached, ok := executableDigestCache.Load(key); ok {
		if digest, valid := cached.(string); valid {
			return digest, resolved, nil
		}
	}
	file, err := os.Open(resolved)
	if err != nil {
		return "", "", err
	}
	h := sha256.New()
	_, readErr := io.Copy(h, file)
	closeErr := file.Close()
	if readErr != nil {
		return "", "", readErr
	}
	if closeErr != nil {
		return "", "", closeErr
	}
	encoded := "sha256:" + hex.EncodeToString(h.Sum(nil))
	executableDigestCache.Store(key, encoded)
	return encoded, resolved, nil
}

func goArchitectureContext(goarch string, features []string) (map[string]string, []string, error) {
	features = append([]string(nil), features...)
	if len(features) == 0 {
		switch goarch {
		case "amd64":
			features = []string{"amd64.v1"}
		case "arm64":
			features = []string{"arm64.v8.0"}
		}
	}
	sort.Strings(features)
	if len(features) == 0 {
		return map[string]string{}, features, nil
	}
	prefix, variable := goarch+".", map[string]string{
		"386": "GO386", "amd64": "GOAMD64", "arm": "GOARM", "arm64": "GOARM64",
		"mips": "GOMIPS", "mips64": "GOMIPS64", "ppc64": "GOPPC64", "riscv64": "GORISCV64", "wasm": "GOWASM",
	}[goarch]
	if variable == "" {
		return nil, nil, fmt.Errorf("architecture features are unsupported for GOARCH %s", goarch)
	}
	values := make([]string, 0, len(features))
	for _, feature := range features {
		if !strings.HasPrefix(feature, prefix) || strings.TrimPrefix(feature, prefix) == "" {
			return nil, nil, fmt.Errorf("architecture feature %q does not match GOARCH %s", feature, goarch)
		}
		values = append(values, strings.TrimPrefix(feature, prefix))
	}
	if goarch == "amd64" && (len(values) != 1 || values[0] < "v1" || values[0] > "v4") {
		return nil, nil, fmt.Errorf("amd64 architecture requires exactly one of amd64.v1 through amd64.v4")
	}
	return map[string]string{variable: strings.Join(values, ",")}, features, nil
}
