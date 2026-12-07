package app

import (
	"errors"
	"fmt"
	"strings"

	"scenery.sh/internal/connectionapi"
)

type AuthConfig struct {
	Enabled               bool                           `json:"enabled"`
	AutoBootstrapDatabase bool                           `json:"auto_bootstrap_database"`
	ErrorRedirectPath     string                         `json:"error_redirect_path,omitempty"`
	GoogleOAuth           AuthGoogleConfig               `json:"google_oauth"`
	OIDC                  AuthOIDCConfig                 `json:"oidc"`
	EmailPassword         AuthEmailPasswordConfig        `json:"email_password"`
	APIKeys               AuthAPIKeysConfig              `json:"api_keys"`
	Delivery              AuthDeliveryConfig             `json:"delivery,omitempty"`
	Connections           []connectionapi.ProviderConfig `json:"connections,omitempty"`
	DevBootstrap          AuthDevBootstrap               `json:"dev_bootstrap"`
}

// AuthDeliveryConfig configures how standard auth delivers invite, email
// verification, and password reset tokens outside development.
type AuthDeliveryConfig struct {
	Mode             string `json:"mode,omitempty"`
	WebhookURL       string `json:"webhook_url,omitempty"`
	WebhookSecretEnv string `json:"webhook_secret_env,omitempty"`
	From             string `json:"from,omitempty"`
	ResendAPIKeyEnv  string `json:"resend_api_key_env,omitempty"`
	ResendAPIURL     string `json:"resend_api_url,omitempty"`
}

type AuthGoogleConfig struct {
	Enabled bool `json:"enabled"`
}

type AuthOIDCConfig struct {
	Enabled bool `json:"enabled"`
}

type AuthEmailPasswordConfig struct {
	Enabled bool `json:"enabled"`
}

// AuthAPIKeyRateLimitConfig defines a per-key rate limit applied to keys issued
// under an API key profile.
type AuthAPIKeyRateLimitConfig struct {
	PerMinute     uint32 `json:"per_minute,omitempty"`
	PerHour       uint32 `json:"per_hour,omitempty"`
	Limit         uint32 `json:"limit,omitempty"`
	WindowSeconds uint32 `json:"window_seconds,omitempty"`
	Burst         uint32 `json:"burst,omitempty"`
}

// AuthAPIKeyProfileConfig defines a named API key family with its own prefix,
// scope policy, per-tenant quota, revocation roles, and optional per-key rate limit.
type AuthAPIKeyProfileConfig struct {
	KeyPrefix          string                     `json:"key_prefix,omitempty"`
	AllowedScopes      map[string][]string        `json:"allowed_scopes,omitempty"`
	MaxActivePerTenant int                        `json:"max_active_per_tenant,omitempty"`
	RevokeRoles        []string                   `json:"revoke_roles,omitempty"`
	RateLimit          *AuthAPIKeyRateLimitConfig `json:"rate_limit,omitempty"`
}

type AuthAPIKeysConfig struct {
	Enabled            bool                               `json:"enabled"`
	KeyPrefix          string                             `json:"key_prefix,omitempty"`
	AllowedScopes      map[string][]string                `json:"allowed_scopes,omitempty"`
	MaxActivePerTenant int                                `json:"max_active_per_tenant,omitempty"`
	RevokeRoles        []string                           `json:"revoke_roles,omitempty"`
	RateLimit          *AuthAPIKeyRateLimitConfig         `json:"rate_limit,omitempty"`
	Profiles           map[string]AuthAPIKeyProfileConfig `json:"profiles,omitempty"`
}

type AuthDevBootstrap struct {
	DefaultUserEmail string `json:"default_user_email"`
	DefaultTenantID  string `json:"default_tenant_id"`
}

func validateAuthBasicsConfig(auth AuthConfig) error {
	if auth.OIDC.Enabled && !auth.Enabled {
		return errors.New("auth.oidc.enabled requires auth.enabled = true")
	}
	if path := strings.TrimSpace(auth.ErrorRedirectPath); path != "" {
		if !auth.Enabled {
			return errors.New("auth.error_redirect_path requires auth.enabled = true")
		}
		if len(path) > 256 || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") ||
			strings.ContainsAny(path, "\\\r\n\x00?#") || strings.Contains(strings.ToLower(path), "scenery") {
			return fmt.Errorf("auth.error_redirect_path %q must be a clean app-relative path starting with /", auth.ErrorRedirectPath)
		}
	}
	return nil
}

func validateAPIKeyPrefix(field, prefix string) error {
	if len(prefix) < 2 || len(prefix) > 16 || strings.Contains(strings.ToLower(prefix), "scenery") {
		return fmt.Errorf("%s must be 2-16 lowercase alphanumeric/underscore characters without framework branding", field)
	}
	for _, r := range prefix {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return fmt.Errorf("%s must contain only lowercase ASCII letters, digits, or underscores", field)
		}
	}
	return nil
}

func validateAPIKeyScopes(field string, scopes map[string][]string) error {
	for scope, roles := range scopes {
		trimmed := strings.TrimSpace(scope)
		if trimmed == "" || trimmed != scope || len(trimmed) > 64 {
			return fmt.Errorf("%s contains invalid scope %q", field, scope)
		}
		for _, r := range trimmed {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != ':' && r != '.' && r != '_' && r != '-' {
				return fmt.Errorf("%s scope %q contains invalid characters", field, scope)
			}
		}
		if len(roles) == 0 {
			return fmt.Errorf("%s.%s must list at least one permitted organization role", field, scope)
		}
		for _, role := range roles {
			if role != "member" && role != "owner" {
				return fmt.Errorf("%s.%s role %q must be \"member\" or \"owner\"", field, scope, role)
			}
		}
	}
	return nil
}

func validateAPIKeyRevokeRoles(field string, revokeRoles []string) error {
	seenRevoke := map[string]bool{}
	for _, role := range revokeRoles {
		if role != "owner" && role != "member" && role != "creator" {
			return fmt.Errorf("%s entry %q must be \"owner\", \"member\", or \"creator\"", field, role)
		}
		if seenRevoke[role] {
			return fmt.Errorf("%s contains duplicate role %q", field, role)
		}
		seenRevoke[role] = true
	}
	return nil
}

func validateAPIKeyRateLimit(field string, rl *AuthAPIKeyRateLimitConfig) error {
	if rl == nil {
		return nil
	}
	effectiveLimit := rl.Limit
	if effectiveLimit == 0 {
		if rl.PerMinute > 0 {
			effectiveLimit = rl.PerMinute
		} else if rl.PerHour > 0 {
			effectiveLimit = rl.PerHour
		}
	}
	if effectiveLimit == 0 || effectiveLimit > 10_000_000 {
		return fmt.Errorf("%s must set a positive limit, per_minute, or per_hour (up to 10000000)", field)
	}
	if rl.WindowSeconds > 86400 {
		return fmt.Errorf("%s.window_seconds must be between 1 and 86400", field)
	}
	if rl.Burst > 1_000_000 {
		return fmt.Errorf("%s.burst must be at most 1000000", field)
	}
	return nil
}

func validateAuthAPIKeysConfig(auth AuthConfig) error {
	cfg := auth.APIKeys
	if cfg.Enabled && !auth.Enabled {
		return errors.New("auth.api_keys.enabled requires auth.enabled = true")
	}
	if prefix := strings.TrimSpace(cfg.KeyPrefix); prefix != "" {
		if err := validateAPIKeyPrefix("auth.api_keys.key_prefix", prefix); err != nil {
			return err
		}
	}
	if err := validateAPIKeyScopes("auth.api_keys.allowed_scopes", cfg.AllowedScopes); err != nil {
		return err
	}
	if cfg.MaxActivePerTenant < 0 || cfg.MaxActivePerTenant > 10000 {
		return fmt.Errorf("auth.api_keys.max_active_per_tenant must be between 0 and 10000")
	}
	if err := validateAPIKeyRevokeRoles("auth.api_keys.revoke_roles", cfg.RevokeRoles); err != nil {
		return err
	}
	if err := validateAPIKeyRateLimit("auth.api_keys.rate_limit", cfg.RateLimit); err != nil {
		return err
	}
	hasFlatPolicy := strings.TrimSpace(cfg.KeyPrefix) != "" ||
		len(cfg.AllowedScopes) > 0 ||
		cfg.MaxActivePerTenant > 0 ||
		len(cfg.RevokeRoles) > 0 ||
		cfg.RateLimit != nil
	if _, hasDefaultProfile := cfg.Profiles["default"]; hasDefaultProfile && hasFlatPolicy {
		return errors.New("auth.api_keys cannot set both flat policy fields (key_prefix, allowed_scopes, max_active_per_tenant, revoke_roles, rate_limit) and profiles.default")
	}
	seenPrefixes := map[string]string{}
	for name, profile := range cfg.Profiles {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" || trimmed != name || len(trimmed) > 48 {
			return fmt.Errorf("auth.api_keys.profiles contains invalid profile name %q", name)
		}
		for i, r := range trimmed {
			valid := (r >= 'a' && r <= 'z') || (i > 0 && ((r >= '0' && r <= '9') || r == '_' || r == '-'))
			if !valid {
				return fmt.Errorf("auth.api_keys.profiles.%s name must start with a lowercase letter and contain only lowercase letters, digits, underscores, or hyphens", name)
			}
		}
		prefixField := fmt.Sprintf("auth.api_keys.profiles.%s.key_prefix", name)
		prefix := strings.TrimSpace(profile.KeyPrefix)
		if prefix == "" {
			if name == "default" {
				prefix = strings.TrimSpace(cfg.KeyPrefix)
				if prefix == "" {
					prefix = "ak_"
				}
			} else {
				return fmt.Errorf("%s is required for named API key profiles", prefixField)
			}
		}
		if err := validateAPIKeyPrefix(prefixField, prefix); err != nil {
			return err
		}
		if other, exists := seenPrefixes[prefix]; exists {
			return fmt.Errorf("auth.api_keys.profiles.%s and %s cannot share key_prefix %q", name, other, prefix)
		}
		seenPrefixes[prefix] = name
		if err := validateAPIKeyScopes(fmt.Sprintf("auth.api_keys.profiles.%s.allowed_scopes", name), profile.AllowedScopes); err != nil {
			return err
		}
		if profile.MaxActivePerTenant < 0 || profile.MaxActivePerTenant > 10000 {
			return fmt.Errorf("auth.api_keys.profiles.%s.max_active_per_tenant must be between 0 and 10000", name)
		}
		if err := validateAPIKeyRevokeRoles(fmt.Sprintf("auth.api_keys.profiles.%s.revoke_roles", name), profile.RevokeRoles); err != nil {
			return err
		}
		if err := validateAPIKeyRateLimit(fmt.Sprintf("auth.api_keys.profiles.%s.rate_limit", name), profile.RateLimit); err != nil {
			return err
		}
	}
	return nil
}

func validateAuthDeliveryConfig(auth AuthConfig) error {
	cfg := auth.Delivery
	mode := strings.TrimSpace(cfg.Mode)
	if mode == "" && strings.TrimSpace(cfg.WebhookURL) == "" && strings.TrimSpace(cfg.WebhookSecretEnv) == "" &&
		strings.TrimSpace(cfg.From) == "" && strings.TrimSpace(cfg.ResendAPIKeyEnv) == "" && strings.TrimSpace(cfg.ResendAPIURL) == "" {
		return nil
	}
	if !auth.Enabled {
		return errors.New("auth.delivery requires auth.enabled = true")
	}
	switch mode {
	case "copyable_link":
		if strings.TrimSpace(cfg.WebhookURL) != "" || strings.TrimSpace(cfg.From) != "" ||
			strings.TrimSpace(cfg.ResendAPIKeyEnv) != "" || strings.TrimSpace(cfg.ResendAPIURL) != "" {
			return errors.New("auth.delivery webhook/resend settings are not valid when auth.delivery.mode = \"copyable_link\"")
		}
	case "webhook":
		rawURL := strings.TrimSpace(cfg.WebhookURL)
		if rawURL == "" {
			return errors.New("auth.delivery.webhook_url is required when auth.delivery.mode = \"webhook\"")
		}
		if !strings.HasPrefix(rawURL, "https://") && !strings.HasPrefix(rawURL, "http://") {
			return fmt.Errorf("auth.delivery.webhook_url %q must use https:// or http://", rawURL)
		}
	case "resend":
		from := strings.TrimSpace(cfg.From)
		if from == "" || !strings.Contains(from, "@") || strings.ContainsAny(from, "\r\n\x00") {
			return errors.New("auth.delivery.from must be a valid sender email address when auth.delivery.mode = \"resend\"")
		}
		if rawURL := strings.TrimSpace(cfg.ResendAPIURL); rawURL != "" {
			if !strings.HasPrefix(rawURL, "https://") && !strings.HasPrefix(rawURL, "http://") {
				return fmt.Errorf("auth.delivery.resend_api_url %q must use https:// or http://", rawURL)
			}
		}
	default:
		return fmt.Errorf("auth.delivery.mode %q must be \"webhook\", \"resend\", or \"copyable_link\"", cfg.Mode)
	}
	return nil
}
