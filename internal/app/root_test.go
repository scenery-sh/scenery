package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestConfigRootFrontend(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		cfg  Config
		want string
	}{
		{name: "explicit", cfg: Config{Root: "admin", Frontends: map[string]FrontendConfig{"web": {}, "admin": {}}}, want: "admin"},
		{name: "single frontend default", cfg: Config{Frontends: map[string]FrontendConfig{"web": {}}}, want: "web"},
		{name: "multiple without root", cfg: Config{Frontends: map[string]FrontendConfig{"web": {}, "admin": {}}}},
		{name: "none", cfg: Config{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.cfg.RootFrontend(); got != tt.want {
				t.Fatalf("RootFrontend() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestResolveEnvAppliesFrontendModes(t *testing.T) {
	cfg := Config{
		Frontends: map[string]FrontendConfig{"web": {Root: "web"}},
		Envs: map[string]EnvConfig{
			"local":      {Default: true, Frontends: map[string]EnvFrontendConfig{"web": {Serve: "development"}}},
			"production": {Frontends: map[string]EnvFrontendConfig{"web": {Serve: "production"}}},
		},
	}
	local, err := cfg.ResolveEnv("")
	if err != nil || local.Name != "local" || local.Frontends["web"].Serve != "development" {
		t.Fatalf("local = %+v, err = %v", local, err)
	}
	production, err := cfg.ResolveEnv("production")
	if err != nil || production.Name != "production" || production.Frontends["web"].Serve != "production" {
		t.Fatalf("production = %+v, err = %v", production, err)
	}
}

func TestResolveEnvDevBootstrapIsPerEnvironment(t *testing.T) {
	root := t.TempDir()
	writeAppTestFile(t, root, ".scenery.json", `{
		"name": "authapp",
		"auth": {
			"enabled": true,
			"dev_bootstrap": {"default_user_email": "dev@example.test"}
		},
		"envs": {
			"local": {"default": true, "dev_bootstrap": true},
			"production": {}
		}
	}`)
	_, cfg, err := DiscoverRoot(root)
	if err != nil {
		t.Fatalf("DiscoverRoot returned error: %v", err)
	}
	local, err := cfg.ResolveEnv("")
	if err != nil || !local.DevBootstrap {
		t.Fatalf("local = %+v, err = %v, want DevBootstrap=true", local, err)
	}
	production, err := cfg.ResolveEnv("production")
	if err != nil || production.DevBootstrap {
		t.Fatalf("production = %+v, err = %v, want DevBootstrap=false", production, err)
	}

	legacy := t.TempDir()
	writeAppTestFile(t, legacy, ".scenery.json", `{
		"name": "legacyapp",
		"auth": {"enabled": true, "dev_bootstrap": {"enabled": true}},
		"envs": {"local": {"default": true}}
	}`)
	if _, _, err := DiscoverRoot(legacy); err == nil {
		t.Fatal("DiscoverRoot accepted removed auth.dev_bootstrap.enabled field")
	}
}

func TestDiscoverRootAuthAPIKeysValidation(t *testing.T) {
	valid := t.TempDir()
	writeAppTestFile(t, valid, ".scenery.json", `{
		"name": "keysapp",
		"auth": {
			"enabled": true,
			"api_keys": {
				"enabled": true,
				"key_prefix": "onlv_",
				"max_active_per_tenant": 25,
				"revoke_roles": ["owner"],
				"allowed_scopes": {
					"maps:read": ["member", "owner"],
					"projects:write": ["owner"]
				}
			}
		},
		"crypto": {
			"enabled": true
		}
	}`)
	_, cfg, err := DiscoverRoot(valid)
	if err != nil {
		t.Fatalf("DiscoverRoot rejected valid auth.api_keys: %v", err)
	}
	if !cfg.Auth.APIKeys.Enabled || cfg.Auth.APIKeys.KeyPrefix != "onlv_" || len(cfg.Auth.APIKeys.AllowedScopes) != 2 ||
		cfg.Auth.APIKeys.MaxActivePerTenant != 25 || len(cfg.Auth.APIKeys.RevokeRoles) != 1 || cfg.Auth.APIKeys.RevokeRoles[0] != "owner" ||
		!cfg.Crypto.Enabled {
		t.Fatalf("APIKeys/Crypto = %+v / %+v", cfg.Auth.APIKeys, cfg.Crypto)
	}

	for _, tc := range []struct {
		name string
		json string
	}{
		{
			name: "enabled without auth.enabled",
			json: `{"name":"a","auth":{"api_keys":{"enabled":true}}}`,
		},
		{
			name: "brand prefix rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"key_prefix":"scenery_"}}}`,
		},
		{
			name: "uppercase prefix rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"key_prefix":"AK_"}}}`,
		},
		{
			name: "invalid scope role rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"allowed_scopes":{"maps:read":["admin"]}}}}`,
		},
		{
			name: "empty scope roles rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"allowed_scopes":{"maps:read":[]}}}}`,
		},
		{
			name: "negative max_active_per_tenant rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"max_active_per_tenant":-1}}}`,
		},
		{
			name: "invalid revoke_roles entry rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"revoke_roles":["admin"]}}}`,
		},
		{
			name: "duplicate revoke_roles entry rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"revoke_roles":["owner","owner"]}}}`,
		},
		{
			name: "oidc enabled without auth.enabled",
			json: `{"name":"a","auth":{"oidc":{"enabled":true}}}`,
		},
		{
			name: "error_redirect_path without leading slash rejected",
			json: `{"name":"a","auth":{"enabled":true,"error_redirect_path":"login"}}`,
		},
		{
			name: "error_redirect_path protocol-relative rejected",
			json: `{"name":"a","auth":{"enabled":true,"error_redirect_path":"//evil.example/login"}}`,
		},
		{
			name: "named profile without key_prefix rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"profiles":{"service":{"max_active_per_tenant":5}}}}}`,
		},
		{
			name: "duplicate profile key_prefix rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"profiles":{"public":{"key_prefix":"pk_"},"service":{"key_prefix":"pk_"}}}}}`,
		},
		{
			name: "invalid profile name rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"profiles":{"BadProfile":{"key_prefix":"pk_"}}}}}`,
		},
		{
			name: "zero profile rate_limit rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"profiles":{"public":{"key_prefix":"pk_","rate_limit":{"burst":10}}}}}}`,
		},
		{
			name: "flat key_prefix with profiles.default rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"key_prefix":"ak_","profiles":{"default":{"key_prefix":"dk_"}}}}}`,
		},
		{
			name: "flat max_active_per_tenant with profiles.default rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"max_active_per_tenant":5,"profiles":{"default":{"key_prefix":"dk_"}}}}}`,
		},
		{
			name: "flat allowed_scopes with profiles.default rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"allowed_scopes":{"maps:read":["member"]},"profiles":{"default":{"key_prefix":"dk_"}}}}}`,
		},
		{
			name: "flat revoke_roles with profiles.default rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"revoke_roles":["owner"],"profiles":{"default":{"key_prefix":"dk_"}}}}}`,
		},
		{
			name: "flat rate_limit with profiles.default rejected",
			json: `{"name":"a","auth":{"enabled":true,"api_keys":{"enabled":true,"rate_limit":{"per_minute":60},"profiles":{"default":{"key_prefix":"dk_"}}}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeAppTestFile(t, dir, ".scenery.json", tc.json)
			if _, _, err := DiscoverRoot(dir); err == nil {
				t.Fatalf("DiscoverRoot accepted invalid config %s", tc.name)
			}
		})
	}
}

func TestDiscoverRootAuthNamedAPIKeyProfilesOIDCAndErrorRedirect(t *testing.T) {
	valid := t.TempDir()
	writeAppTestFile(t, valid, ".scenery.json", `{
		"name": "b2bapp",
		"auth": {
			"enabled": true,
			"error_redirect_path": "/login",
			"oidc": { "enabled": true },
			"api_keys": {
				"enabled": true,
				"profiles": {
					"public": {
						"key_prefix": "pk_",
						"max_active_per_tenant": 10,
						"allowed_scopes": { "maps:read": ["member", "owner"] },
						"rate_limit": { "per_minute": 120, "burst": 20 }
					},
					"service": {
						"key_prefix": "sk_",
						"max_active_per_tenant": 5,
						"revoke_roles": ["owner"],
						"allowed_scopes": { "maps:write": ["owner"] },
						"rate_limit": { "limit": 1000, "window_seconds": 3600, "burst": 50 }
					}
				}
			}
		}
	}`)
	_, cfg, err := DiscoverRoot(valid)
	if err != nil {
		t.Fatalf("DiscoverRoot rejected valid B2B auth config: %v", err)
	}
	if cfg.Auth.ErrorRedirectPath != "/login" || !cfg.Auth.OIDC.Enabled || len(cfg.Auth.APIKeys.Profiles) != 2 {
		t.Fatalf("unexpected Auth config: %+v", cfg.Auth)
	}
	pub := cfg.Auth.APIKeys.Profiles["public"]
	svc := cfg.Auth.APIKeys.Profiles["service"]
	if pub.KeyPrefix != "pk_" || pub.RateLimit == nil || pub.RateLimit.PerMinute != 120 {
		t.Fatalf("unexpected public profile: %+v", pub)
	}
	if svc.KeyPrefix != "sk_" || svc.RateLimit == nil || svc.RateLimit.WindowSeconds != 3600 {
		t.Fatalf("unexpected service profile: %+v", svc)
	}
}

func TestDiscoverRootAcceptsFrontendTauriConfig(t *testing.T) {
	root := t.TempDir()
	writeAppTestFile(t, root, ".scenery.json", `{
		"name": "desktopapp",
		"frontends": {
			"app": {
				"root": "apps/app",
				"tauri": {"root": "apps/desktop"}
			},
			"web": {
				"root": "apps/web",
				"tauri": {}
			}
		},
		"envs": {
			"local": {"default": true}
		}
	}`)

	_, cfg, err := DiscoverRoot(root)
	if err != nil {
		t.Fatalf("DiscoverRoot returned error: %v", err)
	}
	if cfg.Frontends["app"].Tauri == nil || cfg.Frontends["app"].Tauri.Root != "apps/desktop" {
		t.Fatalf("frontends.app.tauri = %+v", cfg.Frontends["app"].Tauri)
	}
	if cfg.Frontends["web"].Tauri == nil || cfg.Frontends["web"].Tauri.Root != "" {
		t.Fatalf("frontends.web.tauri = %+v", cfg.Frontends["web"].Tauri)
	}
	env, err := cfg.ResolveEnv("")
	if err != nil {
		t.Fatalf("ResolveEnv returned error: %v", err)
	}
	if env.Frontends["app"].Tauri == nil || env.Frontends["app"].Tauri.Root != "apps/desktop" {
		t.Fatalf("resolved frontends.app.tauri = %+v", env.Frontends["app"].Tauri)
	}
	if env.Frontends["app"].Tauri == cfg.Frontends["app"].Tauri {
		t.Fatal("resolved env aliases the config tauri pointer")
	}
}

func TestDiscoverRootRejectsInvalidFrontendTauriConfig(t *testing.T) {
	tests := []struct{ name, config, want string }{
		{"unknown field", `{"name":"demo","frontends":{"app":{"root":"apps/app","tauri":{"extra":true}}},"envs":{"local":{"default":true}}}`, `unknown .scenery.json field "frontends.app.tauri.extra"`},
		{"absolute root", `{"name":"demo","frontends":{"app":{"root":"apps/app","tauri":{"root":"/tmp/desktop"}}},"envs":{"local":{"default":true}}}`, "frontends.app.tauri.root must be relative to the app root"},
		{"escaping root", `{"name":"demo","frontends":{"app":{"root":"apps/app","tauri":{"root":"../desktop"}}},"envs":{"local":{"default":true}}}`, "frontends.app.tauri.root must stay beneath the app root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, ".scenery.json"), []byte(tt.config), 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, err := DiscoverRoot(root)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestDiscoverRootRejectsInvalidEnvironmentOwnership(t *testing.T) {
	tests := []struct{ name, config, want string }{
		{"missing envs", `{"name":"demo"}`, "envs must declare environments"},
		{"two defaults", `{"name":"demo","envs":{"local":{"default":true},"other":{"default":true}}}`, "exactly one default"},
		{"top-level deploy", `{"name":"demo","envs":{"local":{"default":true}},"deploy":{}}`, `unknown .scenery.json field "deploy"`},
		{"environment deploy", `{"name":"demo","envs":{"local":{"default":true},"production":{"deploy":{"ssh":["host"]}}}}`, `unknown .scenery.json field "envs.production.deploy"`},
		{"old routing", `{"name":"demo","envs":{"local":{"default":true}},"dev":{"routing":{}}}`, `unknown .scenery.json field "dev"`},
		{"old serve", `{"name":"demo","frontends":{"web":{"root":"web","serve":"production"}},"envs":{"local":{"default":true}}}`, `unknown .scenery.json field "frontends.web.serve"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, ".scenery.json"), []byte(tt.config), 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, err := DiscoverRoot(root)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestDiscoverRootFindsParentFromNestedDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeAppTestFile(t, root, ".scenery.json", `{"name":"canonical"}`)
	child := filepath.Join(root, "apps", "web")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}

	appRoot, cfg, err := DiscoverRoot(child)
	if err != nil {
		t.Fatalf("DiscoverRoot returned error: %v", err)
	}
	if appRoot != root || cfg.Name != "canonical" {
		t.Fatalf("appRoot = %q cfg.Name = %q, want %q canonical", appRoot, cfg.Name, root)
	}
}

func TestDiscoverRootResolvesSymbolicLinksToTheCanonicalRoot(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "checkout", "app")
	writeAppTestFile(t, root, ".scenery.json", `{"name":"linked"}`)
	if err := os.MkdirAll(filepath.Join(root, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(filepath.Join(base, "checkout"), alias); err != nil {
		t.Fatal(err)
	}

	for _, start := range []string{root, filepath.Join(alias, "app"), filepath.Join(alias, "app", "web")} {
		appRoot, cfg, err := DiscoverRoot(start)
		if err != nil {
			t.Fatalf("DiscoverRoot(%q) returned error: %v", start, err)
		}
		if appRoot != root || cfg.ConfigPath != filepath.Join(root, PrimaryConfigFilename) {
			t.Fatalf("DiscoverRoot(%q) = %q with config %q, want canonical %q", start, appRoot, cfg.ConfigPath, root)
		}
	}
}

func TestDiscoverRootRejectsUnknownBuildField(t *testing.T) {
	root := t.TempDir()
	writeAppTestFile(t, root, ".scenery.json", `{
		"name": "nativeapp",
		"build": {
			"go_flags": ["-tags=roofmapnet_native"],
			"shell": "GOFLAGS=-tags=roofmapnet_native"
		}
	}`)

	_, _, err := DiscoverRoot(root)
	if err == nil || !strings.Contains(err.Error(), `unknown .scenery.json field "build.shell"`) {
		t.Fatalf("DiscoverRoot unknown field error = %v", err)
	}
}

func TestDiscoverRootRejectsInvalidWatchIgnoreConfig(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		want    string
	}{
		{name: "empty", pattern: "", want: "watch.ignore contains an empty pattern"},
		{name: "absolute", pattern: "/tmp/cache", want: `watch.ignore pattern "/tmp/cache" must be app-root-relative`},
		{name: "parent", pattern: "../reference", want: `watch.ignore pattern "../reference" must be app-root-relative`},
		{name: "negated", pattern: "!reference/", want: `watch.ignore pattern "!reference/" is invalid`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeAppTestFile(t, root, ".scenery.json", `{
				"name": "watchapp",
				"watch": {
					"ignore": [`+strconv.Quote(tt.pattern)+`]
				}
			}`)

			_, _, err := DiscoverRoot(root)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DiscoverRoot invalid watch.ignore error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestDiscoverRootRejectsUnknownRootFrontend(t *testing.T) {
	root := t.TempDir()
	writeAppTestFile(t, root, ".scenery.json", `{"name":"deployapp","root":"web","frontends":{"admin":{"root":"admin"}},"envs":{"local":{"default":true},"production":{}}}`)
	_, _, err := DiscoverRoot(root)
	want := `root "web" must name a configured frontend (one of: admin)`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("DiscoverRoot error = %v, want %q", err, want)
	}
}

func TestDiscoverRootRejectsInvalidStorageConfig(t *testing.T) {
	t.Run("unknown field", func(t *testing.T) {
		root := t.TempDir()
		writeAppTestFile(t, root, ".scenery.json", `{
			"name": "storageapp",
			"storage": {
				"stores": {
					"app": {
						"kind": "local",
						"bucket": "example"
					}
				}
			}
		}`)
		_, _, err := DiscoverRoot(root)
		if err == nil || !strings.Contains(err.Error(), `unknown .scenery.json field "storage.stores.app.bucket"`) {
			t.Fatalf("DiscoverRoot unknown field error = %v", err)
		}
	})

	t.Run("missing stores", func(t *testing.T) {
		root := t.TempDir()
		writeAppTestFile(t, root, ".scenery.json", `{
			"name": "storageapp",
			"storage": {
				"default": "app"
			}
		}`)
		_, _, err := DiscoverRoot(root)
		if err == nil || !strings.Contains(err.Error(), "storage.stores must define at least one store") {
			t.Fatalf("DiscoverRoot missing stores error = %v", err)
		}
	})

	t.Run("unsupported kind", func(t *testing.T) {
		root := t.TempDir()
		writeAppTestFile(t, root, ".scenery.json", `{
			"name": "storageapp",
			"storage": {
				"stores": {
					"app": {
						"kind": "s3"
					}
				}
			}
		}`)
		_, _, err := DiscoverRoot(root)
		if err == nil || !strings.Contains(err.Error(), `storage.stores.app.kind "s3" is not supported`) {
			t.Fatalf("DiscoverRoot unsupported kind error = %v", err)
		}
	})

	t.Run("default missing", func(t *testing.T) {
		root := t.TempDir()
		writeAppTestFile(t, root, ".scenery.json", `{
			"name": "storageapp",
			"storage": {
				"default": "missing",
				"stores": {
					"app": {
						"kind": "local"
					}
				}
			}
		}`)
		_, _, err := DiscoverRoot(root)
		if err == nil || !strings.Contains(err.Error(), `storage.default "missing" does not match a configured store`) {
			t.Fatalf("DiscoverRoot default error = %v", err)
		}
	})

	t.Run("tenant quota requires tenant_scoped", func(t *testing.T) {
		root := t.TempDir()
		writeAppTestFile(t, root, ".scenery.json", `{
			"name": "storageapp",
			"storage": {
				"stores": {
					"app": {
						"kind": "local",
						"max_tenant_bytes": 1024
					}
				}
			}
		}`)
		_, _, err := DiscoverRoot(root)
		if err == nil || !strings.Contains(err.Error(), "storage.stores.app.max_tenant_bytes requires tenant_scoped to be true") {
			t.Fatalf("DiscoverRoot tenant quota error = %v", err)
		}
	})

	t.Run("negative tenant quota rejected", func(t *testing.T) {
		root := t.TempDir()
		writeAppTestFile(t, root, ".scenery.json", `{
			"name": "storageapp",
			"storage": {
				"stores": {
					"app": {
						"kind": "local",
						"tenant_scoped": true,
						"max_tenant_objects": -5
					}
				}
			}
		}`)
		_, _, err := DiscoverRoot(root)
		if err == nil || !strings.Contains(err.Error(), "storage.stores.app.max_tenant_objects must be >= 0") {
			t.Fatalf("DiscoverRoot negative quota error = %v", err)
		}
	})

	t.Run("valid tenant quotas accepted", func(t *testing.T) {
		root := t.TempDir()
		writeAppTestFile(t, root, ".scenery.json", `{
			"name": "storageapp",
			"storage": {
				"stores": {
					"app": {
						"kind": "local",
						"tenant_scoped": true,
						"max_tenant_bytes": 10485760,
						"max_tenant_objects": 500
					}
				}
			}
		}`)
		_, cfg, err := DiscoverRoot(root)
		if err != nil {
			t.Fatalf("DiscoverRoot returned unexpected error: %v", err)
		}
		store := cfg.Storage.Stores["app"]
		if store.MaxTenantBytes != 10485760 || store.MaxTenantObjects != 500 {
			t.Fatalf("unexpected store quotas: %+v", store)
		}
	})
}

func TestEnvUICatalogOnlyOnLocal(t *testing.T) {
	root := t.TempDir()
	config := `{"name":"demo","frontends":{"web":{"root":"web"}},"envs":{"local":{"default":true},"production":{"ui_catalog":"../ui","frontends":{"web":{"serve":"production"}}}}}`
	if err := os.WriteFile(filepath.Join(root, ".scenery.json"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := DiscoverRoot(root)
	if err == nil || !strings.Contains(err.Error(), "ui_catalog is a local development override") {
		t.Fatalf("error = %v, want ui_catalog rejection", err)
	}

	accepted := t.TempDir()
	config = `{"name":"demo","envs":{"local":{"default":true,"ui_catalog":"../ui"}}}`
	if err := os.WriteFile(filepath.Join(accepted, ".scenery.json"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	_, cfg, err := DiscoverRoot(accepted)
	if err != nil {
		t.Fatalf("DiscoverRoot returned error: %v", err)
	}
	env, err := cfg.ResolveEnv("")
	if err != nil {
		t.Fatal(err)
	}
	if env.UICatalog != "../ui" {
		t.Fatalf("UICatalog = %q, want ../ui", env.UICatalog)
	}
}

func TestResolvedEnvUICatalogDir(t *testing.T) {
	appRoot := t.TempDir()

	env := ResolvedEnv{Name: "local"}
	if dir, missing, err := env.UICatalogDir(appRoot); dir != "" || missing || err != nil {
		t.Fatalf("unset override = (%q, %v, %v), want empty", dir, missing, err)
	}

	env.UICatalog = "no-such-dir"
	if dir, missing, err := env.UICatalogDir(appRoot); dir != "" || !missing || err != nil {
		t.Fatalf("missing dir = (%q, %v, %v), want missing=true", dir, missing, err)
	}

	if err := os.MkdirAll(filepath.Join(appRoot, "bad"), 0o755); err != nil {
		t.Fatal(err)
	}
	env.UICatalog = "bad"
	if _, _, err := env.UICatalogDir(appRoot); err == nil || !strings.Contains(err.Error(), "not a UI catalog root") {
		t.Fatalf("implausible dir error = %v, want catalog-root rejection", err)
	}

	catalog := filepath.Join(appRoot, "catalog")
	if err := os.MkdirAll(catalog, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"index.ts", "package.json"} {
		if err := os.WriteFile(filepath.Join(catalog, marker), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env.UICatalog = "catalog"
	dir, missing, err := env.UICatalogDir(appRoot)
	if err != nil || missing || dir != catalog {
		t.Fatalf("valid dir = (%q, %v, %v), want %q", dir, missing, err, catalog)
	}
}

func writeAppTestFile(t *testing.T, root, rel, contents string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if rel == ".scenery.json" {
		var cfg map[string]any
		if json.Unmarshal([]byte(contents), &cfg) == nil {
			if _, ok := cfg["envs"]; !ok {
				cfg["envs"] = map[string]any{"local": map[string]any{"default": true}}
				if encoded, err := json.Marshal(cfg); err == nil {
					contents = string(encoded)
				}
			}
		}
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func TestRepoRootPrefersLinkedRoot(t *testing.T) {
	previous := linkedRepoRoot
	t.Cleanup(func() { linkedRepoRoot = previous })
	linkedRepoRoot = ""
	if root := RepoRoot(); root != "" {
		if !filepath.IsAbs(root) {
			t.Fatalf("derived repo root %q is not absolute", root)
		}
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
			t.Fatalf("derived repo root %q has no go.mod: %v", root, err)
		}
	}
	linkedRepoRoot = filepath.Join(t.TempDir(), "snapshot") + string(filepath.Separator)
	if got, want := RepoRoot(), filepath.Clean(linkedRepoRoot); got != want {
		t.Fatalf("RepoRoot() = %q, want linked root %q", got, want)
	}
}
