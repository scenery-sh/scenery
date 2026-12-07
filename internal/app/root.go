package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"sort"
	"strings"

	"golang.org/x/mod/semver"
	"scenery.sh/internal/connectionapi"
)

const (
	PrimaryConfigFilename = ".scenery.json"
)

var ErrRootNotFound = errors.New("no .scenery.json found in current directory or any parent")

// ConfigError identifies an authored configuration failure, not an internal fault.
type ConfigError struct{ err error }

func (e *ConfigError) Error() string { return e.err.Error() }
func (e *ConfigError) Unwrap() error { return e.err }

type Config struct {
	ConfigPath       string                    `json:"-"`
	FrameworkVersion string                    `json:"framework_version,omitempty"`
	Name             string                    `json:"name"`
	ID               string                    `json:"id"`
	Root             string                    `json:"root,omitempty"`
	Build            BuildConfig               `json:"build"`
	Frontends        map[string]FrontendConfig `json:"frontends"`
	Envs             map[string]EnvConfig      `json:"envs"`
	Watch            WatchConfig               `json:"watch"`
	Storage          StorageConfig             `json:"storage"`
	Generators       GeneratorsConfig          `json:"generators"`
	Database         DatabaseConfig            `json:"database"`
	Validation       ValidationConfig          `json:"validation"`
	Auth             AuthConfig                `json:"auth"`
	Crypto           CryptoConfig              `json:"crypto,omitempty"`
	Observability    ObservabilityConfig       `json:"observability"`
	Worktrees        WorktreesConfig           `json:"worktrees,omitempty"`
	Assets           []AssetConfig             `json:"assets,omitempty"`
}

// AssetConfig declares a workspace-relative native data file or directory
// (e.g., ML models, weather packs, geospatial fixtures) packaged into bundles,
// OCI images, and/or cloned into linked worktrees.
type AssetConfig struct {
	Name          string `json:"name"`
	Source        string `json:"source"`
	Target        string `json:"target,omitempty"`
	WorktreeClone bool   `json:"worktree_clone,omitempty"`
	Bundle        bool   `json:"bundle,omitempty"`
	Optional      bool   `json:"optional,omitempty"`
}

// MarshalJSON omits optional object sections when they are not configured.
// A zero struct cannot be omitted by encoding/json's omitempty handling.
func (c Config) MarshalJSON() ([]byte, error) {
	type configJSON struct {
		FrameworkVersion string                    `json:"framework_version,omitempty"`
		Name             string                    `json:"name"`
		ID               string                    `json:"id"`
		Root             string                    `json:"root,omitempty"`
		Build            BuildConfig               `json:"build"`
		Frontends        map[string]FrontendConfig `json:"frontends"`
		Envs             map[string]EnvConfig      `json:"envs"`
		Watch            WatchConfig               `json:"watch"`
		Storage          *StorageConfig            `json:"storage,omitempty"`
		Generators       GeneratorsConfig          `json:"generators"`
		Database         DatabaseConfig            `json:"database"`
		Validation       ValidationConfig          `json:"validation"`
		Auth             AuthConfig                `json:"auth"`
		Crypto           *CryptoConfig             `json:"crypto,omitempty"`
		Observability    ObservabilityConfig       `json:"observability"`
		Worktrees        *WorktreesConfig          `json:"worktrees,omitempty"`
		Assets           []AssetConfig             `json:"assets,omitempty"`
	}
	out := configJSON{
		FrameworkVersion: c.FrameworkVersion,
		Name:             c.Name, ID: c.ID, Root: c.Root, Build: c.Build, Frontends: c.Frontends, Envs: c.Envs,
		Watch: c.Watch, Generators: c.Generators,
		Database: c.Database, Validation: c.Validation, Auth: c.Auth,
		Observability: c.Observability, Assets: c.Assets,
	}
	if !c.Storage.IsZero() {
		storage := c.Storage
		if storage.Stores == nil {
			storage.Stores = map[string]StorageStoreConfig{}
		}
		out.Storage = &storage
	}
	if c.Crypto.Enabled {
		crypto := c.Crypto
		out.Crypto = &crypto
	}
	if len(c.Worktrees.Presets) > 0 {
		wt := c.Worktrees
		out.Worktrees = &wt
	}
	return json.Marshal(out)
}

func (c Config) AppID() string {
	if c.ID != "" {
		return c.ID
	}
	return c.Name
}

// RootFrontend returns the frontend that owns / across local development and
// deployment. A single configured frontend owns / by default.
func (c Config) RootFrontend() string {
	if root := strings.TrimSpace(c.Root); root != "" {
		return root
	}
	if len(c.Frontends) != 1 {
		return ""
	}
	for name := range c.Frontends {
		return name
	}
	return ""
}

func (c Config) SourcePath(appRoot string) string {
	if c.ConfigPath != "" {
		return c.ConfigPath
	}
	return ConfigPath(appRoot)
}

func (c Config) SourceRelPath(appRoot string) string {
	rel, err := filepath.Rel(appRoot, c.SourcePath(appRoot))
	if err != nil {
		return filepath.ToSlash(filepath.Base(c.SourcePath(appRoot)))
	}
	return filepath.ToSlash(rel)
}

func ConfigPath(appRoot string) string {
	return filepath.Join(appRoot, PrimaryConfigFilename)
}

func ResolveConfigPath(appRoot string) (string, error) {
	return ConfigPath(appRoot), nil
}

func IsConfigFilename(name string) bool {
	return filepath.Base(name) == PrimaryConfigFilename
}

type BuildConfig struct {
	GoFlags []string `json:"go_flags"`
}

type WatchConfig struct {
	Ignore []string `json:"ignore"`
}

type FrontendConfig struct {
	Root                string               `json:"root"`
	Adapter             string               `json:"adapter,omitempty"`
	Mode                string               `json:"mode,omitempty"`
	Upstream            string               `json:"upstream"`
	AllowSharedUpstream bool                 `json:"allow_shared_upstream"`
	Tauri               *FrontendTauriConfig `json:"tauri,omitempty"`
	Serve               string               `json:"-"`
}

// FrontendTauriConfig marks a frontend as the web surface of a Tauri 2
// desktop shell. Root is the app-root-relative directory containing
// src-tauri/; empty means the frontend root.
type FrontendTauriConfig struct {
	Root string `json:"root"`
}

type EnvConfig struct {
	Default   bool                         `json:"default"`
	Port      int                          `json:"port"`
	PortStart int                          `json:"port_start"`
	PortEnd   int                          `json:"port_end"`
	Frontends map[string]EnvFrontendConfig `json:"frontends"`
	// UICatalog points local development at a live @scenery/ui catalog
	// source directory instead of the binary-embedded copy. Only the
	// default local environment may set it.
	UICatalog string `json:"ui_catalog,omitempty"`
	// DevBootstrap enables POST /users/dev-bootstrap on the development
	// Host for this environment. Disabled by default so environments that
	// do not opt in never expose development sign-in.
	DevBootstrap bool `json:"dev_bootstrap,omitempty"`
}

type EnvFrontendConfig struct {
	Serve string `json:"serve"`
}

type ResolvedEnv struct {
	Name         string
	Default      bool
	Port         int
	PortStart    int
	PortEnd      int
	Frontends    map[string]FrontendConfig
	UICatalog    string
	DevBootstrap bool
}

func (c Config) ResolveEnv(name string) (ResolvedEnv, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		for candidate, env := range c.Envs {
			if env.Default {
				name = candidate
				break
			}
		}
	}
	env, ok := c.Envs[name]
	if !ok {
		return ResolvedEnv{}, fmt.Errorf("environment %q is not declared in envs", name)
	}
	frontends := make(map[string]FrontendConfig, len(c.Frontends))
	for frontendName, frontend := range c.Frontends {
		frontend.Serve = "development"
		if override, exists := env.Frontends[frontendName]; exists && strings.TrimSpace(override.Serve) != "" {
			frontend.Serve = strings.ToLower(strings.TrimSpace(override.Serve))
		}
		if frontend.Serve == "disabled" {
			continue
		}
		if frontend.Tauri != nil {
			tauri := *frontend.Tauri
			frontend.Tauri = &tauri
		}
		frontends[frontendName] = frontend
	}
	return ResolvedEnv{
		Name: name, Default: env.Default,
		Port: env.Port, PortStart: env.PortStart, PortEnd: env.PortEnd,
		Frontends:    frontends,
		UICatalog:    strings.TrimSpace(env.UICatalog),
		DevBootstrap: env.DevBootstrap,
	}, nil
}

// UICatalogDir resolves the environment's ui_catalog development override
// against the app root. missing is true when the override is set but the
// directory does not exist — callers fall back to the embedded catalog so a
// committed relative path never breaks machines without the source checkout.
// A directory that exists without index.ts and package.json is a
// misconfiguration and returns an error.
func (e ResolvedEnv) UICatalogDir(appRoot string) (dir string, missing bool, err error) {
	configured := strings.TrimSpace(e.UICatalog)
	if configured == "" {
		return "", false, nil
	}
	dir = configured
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(appRoot, dir)
	}
	dir = filepath.Clean(dir)
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", true, nil
	}
	if err != nil {
		return "", false, err
	}
	if !info.IsDir() {
		return "", false, fmt.Errorf("envs.%s.ui_catalog %q is not a directory", e.Name, configured)
	}
	for _, marker := range []string{"index.ts", "package.json"} {
		if _, err := os.Stat(filepath.Join(dir, marker)); err != nil {
			return "", false, fmt.Errorf("envs.%s.ui_catalog %q is not a UI catalog root: missing %s", e.Name, configured, marker)
		}
	}
	return dir, false, nil
}

type StorageConfig struct {
	Default string                        `json:"default,omitempty"`
	Stores  map[string]StorageStoreConfig `json:"stores,omitempty"`
}

func (c StorageConfig) IsZero() bool {
	return c.Default == "" && len(c.Stores) == 0
}

type StorageStoreConfig struct {
	Kind             string `json:"kind"`
	Access           string `json:"access,omitempty"`
	TenantScoped     bool   `json:"tenant_scoped,omitempty"`
	MaxObjectBytes   int64  `json:"max_object_bytes,omitempty"`
	MaxTenantBytes   int64  `json:"max_tenant_bytes,omitempty"`
	MaxTenantObjects int64  `json:"max_tenant_objects,omitempty"`
}

type GeneratorsConfig struct {
	SQLC SQLCGeneratorConfig `json:"sqlc"`
}

type SQLCGeneratorConfig struct {
	Provider                string `json:"provider"`
	Config                  string `json:"config"`
	ProjectMigrationSchemas bool   `json:"project_migration_schemas,omitempty"`
}

type DatabaseConfig struct {
	Apply                  DatabaseApplyConfig       `json:"apply"`
	Seed                   DatabaseSeedConfig        `json:"seed"`
	Migrations             []DatabaseMigrationConfig `json:"migrations,omitempty"`
	MigrationsAutoDiscover bool                      `json:"migrations_auto_discover,omitempty"`
	MaxConnections         int                       `json:"max_connections,omitempty"`
}

// DatabaseMigrationConfig selects app-authored ordered SQL for one compiled
// binding. Scenery owns the transaction and ledger, not the transformations.
type DatabaseMigrationConfig struct {
	Service             string `json:"service"`
	Directory           string `json:"directory"`
	InitialVerification string `json:"initial_verification,omitempty"`
}

type DatabaseApplyConfig struct {
	Command string            `json:"command"`
	CWD     string            `json:"cwd"`
	Env     map[string]string `json:"env"`
}

type DatabaseSeedConfig struct {
	Enabled  *bool                       `json:"enabled,omitempty"`
	Commands []DatabaseSeedCommandConfig `json:"commands,omitempty"`
}

// DatabaseSeedCommandConfig declares a deterministic, file-backed data import
// that runs in the database seed phase for one configured service.
type DatabaseSeedCommandConfig struct {
	Name    string            `json:"name"`
	Service string            `json:"service"`
	Command string            `json:"command"`
	Inputs  []string          `json:"inputs"`
	CWD     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

func (c DatabaseSeedConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

type ValidationConfig struct {
	Default    string                             `json:"default"`
	Profiles   map[string]ValidationProfileConfig `json:"profiles"`
	Exemptions []ValidationExemptionConfig        `json:"exemptions,omitempty"`
}

type ValidationExemptionConfig struct {
	Paths  []string `json:"paths"`
	Reason string   `json:"reason"`
}

type ValidationProfileConfig struct {
	Description string                    `json:"description"`
	Cost        string                    `json:"cost"`
	Manual      bool                      `json:"manual,omitempty"`
	Paths       []string                  `json:"paths"`
	Steps       []string                  `json:"steps"`
	Commands    []ValidationCommandConfig `json:"commands,omitempty"`
	Env         map[string]string         `json:"env"`
	Artifacts   []string                  `json:"artifacts"`
}

// ValidationCommandConfig executes literal arguments without a shell, at the app root.
type ValidationCommandConfig struct {
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
}

type AuthConfig struct {
	Enabled               bool                           `json:"enabled"`
	AutoBootstrapDatabase bool                           `json:"auto_bootstrap_database"`
	GoogleOAuth           AuthGoogleConfig               `json:"google_oauth"`
	EmailPassword         AuthEmailPasswordConfig        `json:"email_password"`
	APIKeys               AuthAPIKeysConfig              `json:"api_keys"`
	Delivery              AuthDeliveryConfig             `json:"delivery,omitempty"`
	Connections           []connectionapi.ProviderConfig `json:"connections,omitempty"`
	DevBootstrap          AuthDevBootstrap               `json:"dev_bootstrap"`
}

// AuthDeliveryConfig configures how standard auth delivers invite and email
// verification tokens outside development.
type AuthDeliveryConfig struct {
	Mode             string `json:"mode,omitempty"`
	WebhookURL       string `json:"webhook_url,omitempty"`
	WebhookSecretEnv string `json:"webhook_secret_env,omitempty"`
}

type WorktreesConfig struct {
	Presets map[string]WorktreePresetConfig `json:"presets,omitempty"`
}

// WorktreePresetConfig defines a named development fixture applied by
// `scenery worktree create <name> --preset <preset>`.
type WorktreePresetConfig struct {
	Snapshot     string `json:"snapshot,omitempty"`
	ExpectSHA256 string `json:"expect_sha256,omitempty"`
	DB           bool   `json:"db,omitempty"`
	Storage      bool   `json:"storage,omitempty"`
	PrepareDB    bool   `json:"prepare_db,omitempty"`
	Mode         string `json:"mode,omitempty"`
}

type AuthGoogleConfig struct {
	Enabled bool `json:"enabled"`
}

type AuthEmailPasswordConfig struct {
	Enabled bool `json:"enabled"`
}

type AuthAPIKeysConfig struct {
	Enabled            bool                `json:"enabled"`
	KeyPrefix          string              `json:"key_prefix,omitempty"`
	AllowedScopes      map[string][]string `json:"allowed_scopes,omitempty"`
	MaxActivePerTenant int                 `json:"max_active_per_tenant,omitempty"`
	RevokeRoles        []string            `json:"revoke_roles,omitempty"`
}

// CryptoConfig declares host-managed envelope encryption inputs
// (crypto.seal_key and crypto.seal_key_previous) for scenery.sh/crypto.
type CryptoConfig struct {
	Enabled bool `json:"enabled,omitempty"`
}

type AuthDevBootstrap struct {
	DefaultUserEmail string `json:"default_user_email"`
	DefaultTenantID  string `json:"default_tenant_id"`
}

type ObservabilityConfig struct {
	Logs    EndpointFilterConfig `json:"logs"`
	Tracing EndpointFilterConfig `json:"tracing"`
}

type EndpointFilterConfig struct {
	IncludeEndpoints []string `json:"include_endpoints"`
	ExcludeEndpoints []string `json:"exclude_endpoints"`
}

// DiscoverRoot returns the canonical app root, with symbolic links resolved,
// so build workspaces, build state and build identities follow the checkout
// rather than the spelling that reached it.
func DiscoverRoot(start string) (string, Config, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", Config{}, err
	}
	for {
		path, data, err := readConfigCandidate(dir)
		if err != nil {
			return "", Config{}, err
		}
		if path != "" {
			if dir, err = filepath.EvalSymlinks(dir); err != nil {
				return "", Config{}, err
			}
			cfg, err := ParseConfig(dir, data)
			if err != nil {
				return "", Config{}, err
			}
			return dir, cfg, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", Config{}, ErrRootNotFound
}

// ParseConfig validates exact captured .scenery.json bytes for appRoot. Long-
// lived owners use it to keep configuration consumption bound to the same
// source snapshot as compilation and workspace preparation.
func ParseConfig(appRoot string, data []byte) (Config, error) {
	root, err := filepath.Abs(appRoot)
	if err != nil {
		return Config{}, err
	}
	path := ConfigPath(root)
	var cfg Config
	if err := decodeConfig(path, data, &cfg); err != nil {
		return Config{}, err
	}
	cfg.ConfigPath = path
	if cfg.Name == "" {
		cfg.Name = cfg.ID
	}
	if cfg.Name == "" {
		return Config{}, &ConfigError{fmt.Errorf("%s must define a non-empty name or id", path)}
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, &ConfigError{fmt.Errorf("%s: %w", path, err)}
	}
	return cfg, nil
}

func readConfigCandidate(dir string) (string, []byte, error) {
	path := filepath.Join(dir, PrimaryConfigFilename)
	data, err := os.ReadFile(path)
	if err == nil {
		return path, data, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", nil, err
	}
	return "", nil, nil
}

func (c Config) Validate() error {
	if err := validateFrameworkVersion(c.FrameworkVersion); err != nil {
		return err
	}
	if err := connectionapi.ValidateProviders(c.Auth.Connections); err != nil {
		return err
	}
	if err := validateAuthAPIKeysConfig(c.Auth); err != nil {
		return err
	}
	if err := validateAuthDeliveryConfig(c.Auth); err != nil {
		return err
	}
	if err := validateWorktreesConfig(c.Worktrees); err != nil {
		return err
	}
	if err := validateAssetsConfig(c.Assets); err != nil {
		return err
	}
	if c.Database.MaxConnections < 0 || c.Database.MaxConnections > 4096 {
		return fmt.Errorf("database.max_connections must be between 0 and 4096")
	}
	if (len(c.Database.Migrations) > 0 || c.Database.MigrationsAutoDiscover) && strings.TrimSpace(c.Database.Apply.Command) != "" {
		return fmt.Errorf("database.migrations/migrations_auto_discover and database.apply.command are mutually exclusive schema owners")
	}
	if err := c.validateWatch(); err != nil {
		return err
	}
	if err := c.validateFrontends(); err != nil {
		return err
	}
	if err := c.validateEnvs(); err != nil {
		return err
	}
	return c.validateStorage()
}

func validateAuthAPIKeysConfig(auth AuthConfig) error {
	cfg := auth.APIKeys
	if cfg.Enabled && !auth.Enabled {
		return errors.New("auth.api_keys.enabled requires auth.enabled = true")
	}
	if prefix := strings.TrimSpace(cfg.KeyPrefix); prefix != "" {
		if len(prefix) < 2 || len(prefix) > 16 || strings.Contains(strings.ToLower(prefix), "scenery") {
			return fmt.Errorf("auth.api_keys.key_prefix must be 2-16 lowercase alphanumeric/underscore characters without framework branding")
		}
		for _, r := range prefix {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
				return fmt.Errorf("auth.api_keys.key_prefix must contain only lowercase ASCII letters, digits, or underscores")
			}
		}
	}
	for scope, roles := range cfg.AllowedScopes {
		trimmed := strings.TrimSpace(scope)
		if trimmed == "" || trimmed != scope || len(trimmed) > 64 {
			return fmt.Errorf("auth.api_keys.allowed_scopes contains invalid scope %q", scope)
		}
		for _, r := range trimmed {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != ':' && r != '.' && r != '_' && r != '-' {
				return fmt.Errorf("auth.api_keys.allowed_scopes scope %q contains invalid characters", scope)
			}
		}
		if len(roles) == 0 {
			return fmt.Errorf("auth.api_keys.allowed_scopes.%s must list at least one permitted organization role", scope)
		}
		for _, role := range roles {
			if role != "member" && role != "owner" {
				return fmt.Errorf("auth.api_keys.allowed_scopes.%s role %q must be \"member\" or \"owner\"", scope, role)
			}
		}
	}
	if cfg.MaxActivePerTenant < 0 || cfg.MaxActivePerTenant > 10000 {
		return fmt.Errorf("auth.api_keys.max_active_per_tenant must be between 0 and 10000")
	}
	seenRevoke := map[string]bool{}
	for _, role := range cfg.RevokeRoles {
		if role != "owner" && role != "member" && role != "creator" {
			return fmt.Errorf("auth.api_keys.revoke_roles entry %q must be \"owner\", \"member\", or \"creator\"", role)
		}
		if seenRevoke[role] {
			return fmt.Errorf("auth.api_keys.revoke_roles contains duplicate role %q", role)
		}
		seenRevoke[role] = true
	}
	return nil
}

func validateAuthDeliveryConfig(auth AuthConfig) error {
	cfg := auth.Delivery
	mode := strings.TrimSpace(cfg.Mode)
	if mode == "" && strings.TrimSpace(cfg.WebhookURL) == "" && strings.TrimSpace(cfg.WebhookSecretEnv) == "" {
		return nil
	}
	if !auth.Enabled {
		return errors.New("auth.delivery requires auth.enabled = true")
	}
	switch mode {
	case "copyable_link":
		if strings.TrimSpace(cfg.WebhookURL) != "" {
			return errors.New("auth.delivery.webhook_url is only valid when auth.delivery.mode = \"webhook\"")
		}
	case "webhook":
		rawURL := strings.TrimSpace(cfg.WebhookURL)
		if rawURL == "" {
			return errors.New("auth.delivery.webhook_url is required when auth.delivery.mode = \"webhook\"")
		}
		if !strings.HasPrefix(rawURL, "https://") && !strings.HasPrefix(rawURL, "http://") {
			return fmt.Errorf("auth.delivery.webhook_url %q must use https:// or http://", rawURL)
		}
	default:
		return fmt.Errorf("auth.delivery.mode %q must be \"webhook\" or \"copyable_link\"", cfg.Mode)
	}
	return nil
}

func validateAssetsConfig(assets []AssetConfig) error {
	seenNames := map[string]bool{}
	seenTargets := map[string]bool{}
	for i, asset := range assets {
		name := strings.TrimSpace(asset.Name)
		if name == "" || name != asset.Name {
			return fmt.Errorf("assets[%d].name must be a non-empty trimmed identifier", i)
		}
		if seenNames[name] {
			return fmt.Errorf("assets contains duplicate name %q", name)
		}
		seenNames[name] = true
		src := strings.TrimSpace(asset.Source)
		if src == "" || filepath.IsAbs(src) {
			return fmt.Errorf("assets.%s.source must be a workspace-relative path", name)
		}
		cleanSrc := filepath.Clean(filepath.FromSlash(src))
		if cleanSrc == "." || cleanSrc == ".." || strings.HasPrefix(cleanSrc, ".."+string(filepath.Separator)) {
			return fmt.Errorf("assets.%s.source must stay within the workspace", name)
		}
		target := strings.TrimSpace(asset.Target)
		if target == "" {
			target = filepath.ToSlash(cleanSrc)
		}
		if filepath.IsAbs(target) {
			return fmt.Errorf("assets.%s.target must be a relative path", name)
		}
		cleanTarget := filepath.Clean(filepath.FromSlash(target))
		if cleanTarget == "." || cleanTarget == ".." || strings.HasPrefix(cleanTarget, ".."+string(filepath.Separator)) {
			return fmt.Errorf("assets.%s.target must stay within the assets directory", name)
		}
		slashTarget := filepath.ToSlash(cleanTarget)
		if seenTargets[slashTarget] {
			return fmt.Errorf("assets contains duplicate target path %q", slashTarget)
		}
		seenTargets[slashTarget] = true
	}
	return nil
}

func validateWorktreesConfig(cfg WorktreesConfig) error {
	for name, preset := range cfg.Presets {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" || trimmed != name {
			return fmt.Errorf("worktrees.presets contains invalid preset name %q", name)
		}
		snap := strings.TrimSpace(preset.Snapshot)
		if snap == "" && !preset.PrepareDB {
			return fmt.Errorf("worktrees.presets.%s must set snapshot or prepare_db = true", name)
		}
		if snap != "" {
			if filepath.IsAbs(snap) || strings.HasPrefix(filepath.Clean(snap), "..") {
				return fmt.Errorf("worktrees.presets.%s.snapshot %q must be an app-root-relative path", name, snap)
			}
			if !preset.DB && !preset.Storage {
				return fmt.Errorf("worktrees.presets.%s with snapshot must enable db and/or storage", name)
			}
		}
		if mode := strings.TrimSpace(preset.Mode); mode != "" && mode != "overwrite" && mode != "merge" {
			return fmt.Errorf("worktrees.presets.%s.mode %q must be \"overwrite\" or \"merge\"", name, mode)
		}
	}
	return nil
}

func validateFrameworkVersion(version string) error {
	if version != "" && semver.Canonical(version) != version {
		return fmt.Errorf("framework_version must be an exact version such as v0.3.7")
	}
	return nil
}

// ReadFrameworkVersion reads only the bootstrap pin, without interpreting
// application settings that may belong to another framework version.
func ReadFrameworkVersion(appRoot string) (string, error) {
	path, data, err := readConfigCandidate(appRoot)
	if err != nil || path == "" {
		return "", err
	}
	var partial struct {
		Version string `json:"framework_version"`
	}
	if err := json.Unmarshal(data, &partial); err != nil {
		return "", fmt.Errorf("%s: decode framework_version: %w", path, err)
	}
	return partial.Version, validateFrameworkVersion(partial.Version)
}

func (c Config) validateWatch() error {
	for _, pattern := range c.Watch.Ignore {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			return errors.New("watch.ignore contains an empty pattern")
		}
		clean := filepath.ToSlash(filepath.Clean(strings.TrimRight(pattern, "/")))
		if filepath.IsAbs(pattern) || strings.HasPrefix(clean, "../") || clean == ".." || strings.Contains(clean, "/../") {
			return fmt.Errorf("watch.ignore pattern %q must be app-root-relative", pattern)
		}
		if strings.HasPrefix(pattern, "!") {
			return fmt.Errorf("watch.ignore pattern %q is invalid; watch.ignore only supports exclusions", pattern)
		}
	}
	return nil
}

func (c Config) validateFrontends() error {
	if root := strings.TrimSpace(c.Root); root != "" {
		if _, ok := c.Frontends[root]; !ok {
			names := make([]string, 0, len(c.Frontends))
			for name := range c.Frontends {
				names = append(names, name)
			}
			sort.Strings(names)
			available := strings.Join(names, ", ")
			if available == "" {
				available = "none configured"
			}
			return fmt.Errorf("root %q must name a configured frontend (one of: %s)", root, available)
		}
	}
	for name, frontend := range c.Frontends {
		if frontend.Adapter != "" || frontend.Mode != "" {
			if frontend.Adapter != "vite" || frontend.Mode != "static" || !filepath.IsLocal(frontend.Root) || frontend.Upstream != "" {
				return fmt.Errorf("frontends.%s requires adapter vite, mode static, a workspace-relative root, and a managed upstream", name)
			}
		}
		if frontend.Tauri == nil {
			continue
		}
		root := strings.TrimSpace(frontend.Tauri.Root)
		if root == "" {
			continue
		}
		if filepath.IsAbs(root) {
			return fmt.Errorf("frontends.%s.tauri.root must be relative to the app root", name)
		}
		if cleaned := filepath.Clean(root); cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			return fmt.Errorf("frontends.%s.tauri.root must stay beneath the app root", name)
		}
	}
	return nil
}

func (c Config) validateEnvs() error {
	if len(c.Envs) == 0 {
		return errors.New("envs must declare environments and exactly one default")
	}
	defaults := 0
	for name, env := range c.Envs {
		if !isStorageIdentifier(name) {
			return fmt.Errorf("envs.%s name is invalid; use lowercase letters, numbers, dots, underscores, or dashes", name)
		}
		if env.Default {
			defaults++
		}
		if name == "local" && !env.Default {
			return errors.New("envs.local must be the default environment")
		}
		if strings.TrimSpace(env.UICatalog) != "" && name != "local" {
			return fmt.Errorf("envs.%s.ui_catalog is a local development override; only envs.local may set it", name)
		}
		for frontendName, override := range env.Frontends {
			if _, ok := c.Frontends[frontendName]; !ok {
				return fmt.Errorf("envs.%s.frontends.%s does not match a configured frontend", name, frontendName)
			}
			serve := strings.ToLower(strings.TrimSpace(override.Serve))
			if serve != "development" && serve != "production" && serve != "disabled" {
				return fmt.Errorf("envs.%s.frontends.%s.serve must be \"development\", \"production\", or \"disabled\"", name, frontendName)
			}
			if serve == "disabled" && frontendName == c.RootFrontend() {
				return fmt.Errorf("envs.%s.frontends.%s cannot disable the root frontend", name, frontendName)
			}
		}
	}
	if defaults != 1 {
		return fmt.Errorf("envs must declare exactly one default environment; found %d", defaults)
	}
	if _, ok := c.Envs["local"]; !ok {
		return errors.New("envs.local must declare the default local environment")
	}
	return nil
}

func (c Config) validateStorage() error {
	cfg := c.Storage
	if cfg.IsZero() {
		return nil
	}
	if len(cfg.Stores) == 0 {
		return errors.New("storage.stores must define at least one store")
	}
	for name, store := range cfg.Stores {
		if strings.TrimSpace(name) == "" {
			return errors.New("storage.stores contains an empty store name")
		}
		if !isStorageIdentifier(name) {
			return fmt.Errorf("storage.stores.%s name is invalid; use lowercase letters, numbers, dots, underscores, or dashes", name)
		}
		kind := strings.TrimSpace(store.Kind)
		switch kind {
		case "", "local":
		default:
			return fmt.Errorf("storage.stores.%s.kind %q is not supported; use %q", name, kind, "local")
		}
		access := strings.TrimSpace(store.Access)
		switch access {
		case "", "auth", "private":
		default:
			return fmt.Errorf("storage.stores.%s.access %q is not supported; use %q or %q", name, access, "auth", "private")
		}
		if store.MaxObjectBytes < 0 {
			return fmt.Errorf("storage.stores.%s.max_object_bytes must be >= 0", name)
		}
		if store.MaxTenantBytes < 0 {
			return fmt.Errorf("storage.stores.%s.max_tenant_bytes must be >= 0", name)
		}
		if store.MaxTenantObjects < 0 {
			return fmt.Errorf("storage.stores.%s.max_tenant_objects must be >= 0", name)
		}
		if store.MaxTenantBytes > 0 && !store.TenantScoped {
			return fmt.Errorf("storage.stores.%s.max_tenant_bytes requires tenant_scoped to be true", name)
		}
		if store.MaxTenantObjects > 0 && !store.TenantScoped {
			return fmt.Errorf("storage.stores.%s.max_tenant_objects requires tenant_scoped to be true", name)
		}
	}
	if def := strings.TrimSpace(cfg.Default); def != "" {
		if _, ok := cfg.Stores[def]; !ok {
			return fmt.Errorf("storage.default %q does not match a configured store", def)
		}
	}
	return nil
}

func isStorageIdentifier(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func decodeConfig(path string, data []byte, cfg *Config) (err error) {
	defer func() {
		if err != nil {
			err = &ConfigError{err}
		}
	}()
	if err := rejectUnknownConfigFields(path, data); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return fmt.Errorf("%s: decode %s: %w", path, filepath.Base(path), err)
	}
	return nil
}

func ReadWatchIgnorePatterns(appRoot string) ([]string, error) {
	path, data, err := readConfigCandidate(appRoot)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, nil
	}
	var partial struct {
		Watch WatchConfig `json:"watch"`
	}
	if err := json.Unmarshal(data, &partial); err != nil {
		return nil, fmt.Errorf("%s: decode %s watch.ignore: %w", path, filepath.Base(path), err)
	}
	return append([]string(nil), partial.Watch.Ignore...), nil
}

func rejectUnknownConfigFields(path string, data []byte) error {
	var raw any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("%s: decode %s: %w", path, filepath.Base(path), err)
	}
	if err := rejectUnknownFieldsValue(raw, reflect.TypeFor[Config](), nil, filepath.Base(path)); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func rejectUnknownFieldsValue(value any, typ reflect.Type, path []string, configName string) error {
	typ = indirectType(typ)
	switch typ.Kind() {
	case reflect.Struct:
		obj, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		fields := jsonStructFields(typ)
		for name, child := range obj {
			field, ok := fields[name]
			childPath := appendJSONPath(path, name)
			if !ok {
				return unknownConfigFieldError(childPath, configName)
			}
			if err := rejectUnknownFieldsValue(child, field.Type, childPath, configName); err != nil {
				return err
			}
		}
	case reflect.Map:
		obj, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		elem := indirectType(typ.Elem())
		if elem.Kind() != reflect.Struct {
			return nil
		}
		for name, child := range obj {
			if err := rejectUnknownFieldsValue(child, elem, appendJSONPath(path, name), configName); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		items, ok := value.([]any)
		if !ok {
			return nil
		}
		for i, child := range items {
			if err := rejectUnknownFieldsValue(child, typ.Elem(), appendJSONIndex(path, i), configName); err != nil {
				return err
			}
		}
	}
	return nil
}

func unknownConfigFieldError(path []string, configName string) error {
	jsonPath := strings.Join(path, ".")
	if len(path) == 2 && path[0] == "storage" && (path[1] == "cell_id" || path[1] == "share") {
		return &StorageMigrationError{Field: jsonPath}
	}
	return fmt.Errorf("unknown %s field %q", configName, jsonPath)
}

func jsonStructFields(typ reflect.Type) map[string]reflect.StructField {
	fields := make(map[string]reflect.StructField)
	for field := range typ.Fields() {
		if field.PkgPath != "" {
			continue
		}
		name := field.Name
		if tag := field.Tag.Get("json"); tag != "" {
			name = strings.Split(tag, ",")[0]
		}
		if name == "-" {
			continue
		}
		fields[name] = field
	}
	return fields
}

func indirectType(typ reflect.Type) reflect.Type {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	return typ
}

func appendJSONPath(path []string, field string) []string {
	next := make([]string, 0, len(path)+1)
	next = append(next, path...)
	next = append(next, field)
	return next
}

func appendJSONIndex(path []string, index int) []string {
	next := make([]string, len(path))
	copy(next, path)
	if len(next) == 0 {
		return []string{fmt.Sprintf("[%d]", index)}
	}
	next[len(next)-1] = fmt.Sprintf("%s[%d]", next[len(next)-1], index)
	return next
}

// linkedRepoRoot names the Scenery source root a producer was compiled from.
// Framework producers and the repository harness binary set it through the
// linker (internal/build.FrameworkProducerLinkerFlags): a -trimpath build
// reports module-relative runtime.Caller paths, which name no directory.
var linkedRepoRoot string

// ExecutableRelativeRoot prefixes a linked root that is a slash-separated
// path relative to the directory of the running executable.
const ExecutableRelativeRoot = "@executable/"

// RepoRoot returns the Scenery source root this executable was compiled from:
// the linked root when the producer recorded one, otherwise the directory
// derived from this file's absolute compile-time path. It is empty for a
// -trimpath build that recorded no root.
func RepoRoot() string {
	if relative, ok := strings.CutPrefix(linkedRepoRoot, ExecutableRelativeRoot); ok {
		// The root is named relative to this executable, so producers of one
		// source are the same bytes wherever their application keeps them.
		executable, err := os.Executable()
		if err == nil {
			executable, err = filepath.EvalSymlinks(executable)
		}
		if err != nil {
			return ""
		}
		return filepath.Clean(filepath.Join(filepath.Dir(executable), filepath.FromSlash(relative)))
	}
	if linkedRepoRoot != "" {
		return filepath.Clean(linkedRepoRoot)
	}
	_, file, _, ok := goruntime.Caller(0)
	if !ok || !filepath.IsAbs(file) {
		return ""
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}
