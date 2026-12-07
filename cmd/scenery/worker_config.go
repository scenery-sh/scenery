package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"scenery.sh/auth"
	"scenery.sh/internal/app"
	"scenery.sh/internal/appconfig"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/workerplan"
	workerruntime "scenery.sh/runtime"
)

func (bundle *workerBundle) projectConfig(result *compiler.Result, env *app.ResolvedEnv) error {
	_, cfg, err := app.DiscoverRoot(result.Root)
	if err != nil {
		return err
	}
	catalog, err := appconfig.BuildCatalog(result.Manifest, configFrameworkOptions(cfg))
	if err != nil {
		return err
	}
	bundle.Host.DatabaseMaxConnections = cfg.Database.MaxConnections
	bundle.Host.Observability = workerplan.ObservabilityConfig{
		Logs:    workerplan.EndpointFilterConfig(cfg.Observability.Logs),
		Tracing: workerplan.EndpointFilterConfig(cfg.Observability.Tracing),
	}
	if cfg.Auth.Enabled {
		keyPrefix := strings.TrimSpace(cfg.Auth.APIKeys.KeyPrefix)
		if keyPrefix == "" && len(cfg.Auth.APIKeys.Profiles) == 0 {
			keyPrefix = "ak_"
		}
		var profiles map[string]workerplan.APIKeyProfile
		if len(cfg.Auth.APIKeys.Profiles) > 0 {
			profiles = make(map[string]workerplan.APIKeyProfile, len(cfg.Auth.APIKeys.Profiles))
			for name, prof := range cfg.Auth.APIKeys.Profiles {
				profPrefix := strings.TrimSpace(prof.KeyPrefix)
				if profPrefix == "" && name == "default" {
					profPrefix = keyPrefix
				}
				profiles[name] = workerplan.APIKeyProfile{
					KeyPrefix:          profPrefix,
					AllowedScopes:      prof.AllowedScopes,
					MaxActivePerTenant: prof.MaxActivePerTenant,
					RevokeRoles:        prof.RevokeRoles,
					RateLimit:          projectAPIKeyRateLimit(name, prof.RateLimit),
				}
			}
		}
		bundle.Auth = &workerplan.StandardAuth{
			Enabled:           true,
			ErrorRedirectPath: strings.TrimSpace(cfg.Auth.ErrorRedirectPath),
			GoogleOAuth:       workerplan.GoogleOAuth{Enabled: cfg.Auth.GoogleOAuth.Enabled},
			OIDC:              workerplan.OIDC{Enabled: cfg.Auth.OIDC.Enabled},
			EmailPassword:     workerplan.EmailPassword{Enabled: cfg.Auth.EmailPassword.Enabled},
			APIKeys: workerplan.APIKeys{
				Enabled:            cfg.Auth.APIKeys.Enabled,
				KeyPrefix:          keyPrefix,
				AllowedScopes:      cfg.Auth.APIKeys.AllowedScopes,
				MaxActivePerTenant: cfg.Auth.APIKeys.MaxActivePerTenant,
				RevokeRoles:        cfg.Auth.APIKeys.RevokeRoles,
				RateLimit:          projectAPIKeyRateLimit("default", cfg.Auth.APIKeys.RateLimit),
				Profiles:           profiles,
			},
			Delivery: workerplan.AuthDelivery{
				Mode:             strings.TrimSpace(cfg.Auth.Delivery.Mode),
				WebhookURL:       strings.TrimSpace(cfg.Auth.Delivery.WebhookURL),
				WebhookSecretEnv: strings.TrimSpace(cfg.Auth.Delivery.WebhookSecretEnv),
				From:             strings.TrimSpace(cfg.Auth.Delivery.From),
				ResendAPIKeyEnv:  strings.TrimSpace(cfg.Auth.Delivery.ResendAPIKeyEnv),
				ResendAPIURL:     strings.TrimSpace(cfg.Auth.Delivery.ResendAPIURL),
			},
			Connections: cfg.Auth.Connections,
			DevBootstrap: workerplan.DevBootstrap{
				Enabled: env != nil && env.DevBootstrap, DefaultUserEmail: cfg.Auth.DevBootstrap.DefaultUserEmail,
				DefaultTenantID: cfg.Auth.DevBootstrap.DefaultTenantID,
			},
		}
		if cfg.Auth.AutoBootstrapDatabase {
			bundle.Auth.BootstrapSQL, err = auth.StandardSchemaSQL()
			if err != nil {
				return err
			}
		}
	}
	for _, input := range catalog.Inputs {
		if input.Public || consumes(input, hostConsumer) {
			bundle.HostConfigKeys = append(bundle.HostConfigKeys, input.Key)
		}
		for index, program := range bundle.Programs {
			selected := false
			if program.Runtime == "go" {
				if len(program.Services) > 0 {
					for _, svc := range program.Services {
						if consumes(input, svc) {
							selected = true
							break
						}
					}
				} else {
					selected = consumes(input, program.Service)
				}
			} else {
				for _, consumer := range input.Consumers {
					selected = selected || consumer.Service == program.Service
				}
			}
			if selected {
				bundle.Programs[index].ConfigKeys = append(program.ConfigKeys, input.Key)
			}
		}
	}
	return nil
}

func (bundle *workerBundle) resolveDevelopmentConfig(ctx context.Context, compiled *compiler.Result, cfg app.Config, envName string) error {
	env, err := cfg.ResolveEnv(envName)
	if err != nil {
		return err
	}
	if bundle.Auth != nil {
		bundle.Auth.DevBootstrap.Enabled = env.DevBootstrap
	}
	store, err := devConfigStore(cfg)
	if err != nil {
		return err
	}
	document, err := devConfigDocument(store, cfg, env)
	if err != nil {
		return err
	}
	resolution, err := resolveDevConfig(ctx, compiled.Manifest, cfg, env, store, document, []string{applicationConsumer}, func() (appconfig.SecretBackend, error) {
		return defaultConfigSecretBackend(store)
	})
	if err != nil {
		return err
	}
	bundle.config, err = workerruntime.DecodeConfigSnapshot(resolution.snapshotFor(applicationConsumer).data)
	return err
}

func (bundle *workerBundle) setWorkerConfig() {
	for index, program := range bundle.Programs {
		snapshot := projectWorkerConfig(bundle.config, program.Service, program.ConfigKeys)
		bundle.Programs[index].config = snapshot
	}
}

func projectWorkerConfig(base *workerruntime.ConfigSnapshot, consumer string, keys []string) *workerruntime.ConfigSnapshot {
	if base == nil {
		return nil
	}
	projected := workerruntime.ConfigSnapshot{
		Kind: base.Kind, AppID: base.AppID, Environment: base.Environment, Revision: base.Revision,
		CatalogRevision: base.CatalogRevision, Consumer: consumer,
		Values: make(map[string]json.RawMessage), Secrets: make(map[string][]byte), Public: []string{},
	}
	for _, key := range keys {
		if value, ok := base.Values[key]; ok {
			projected.Values[key] = value
		}
		if secret, ok := base.Secrets[key]; ok {
			projected.Secrets[key] = secret
		}
		if slices.Contains(base.Public, key) {
			projected.Public = append(projected.Public, key)
		}
	}
	return &projected
}

func projectAPIKeyRateLimit(profile string, rl *app.AuthAPIKeyRateLimitConfig) *workerplan.ContractRateLimit {
	if rl == nil {
		return nil
	}
	var limit, windowSeconds uint32
	switch {
	case rl.Limit > 0:
		limit = rl.Limit
		windowSeconds = rl.WindowSeconds
		if windowSeconds == 0 {
			windowSeconds = 60
		}
	case rl.PerMinute > 0:
		limit = rl.PerMinute
		windowSeconds = 60
	case rl.PerHour > 0:
		limit = rl.PerHour
		windowSeconds = 3600
	default:
		return nil
	}
	burst := rl.Burst
	if burst == 0 {
		burst = min(limit, uint32(1_000_000))
	}
	out := &workerplan.ContractRateLimit{
		Bucket:        "api_key_profile:" + profile,
		Limit:         limit,
		WindowSeconds: windowSeconds,
		Burst:         burst,
		Key:           "api_key",
	}
	if windowSeconds == 60 {
		out.PerMinute = limit
	}
	return out
}
