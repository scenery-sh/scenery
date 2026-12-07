package app

import (
	"testing"
)

func TestAuthDeliveryAndWorktreePresetValidation(t *testing.T) {
	validJSON := []byte(`{
		"name": "demo",
		"envs": {
			"local": { "default": true, "port": 4920 }
		},
		"auth": {
			"enabled": true,
			"delivery": {
				"mode": "webhook",
				"webhook_url": "https://hooks.example.com/auth",
				"webhook_secret_env": "AUTH_HOOK_SECRET"
			}
		},
		"worktrees": {
			"presets": {
				"small": {
					"snapshot": "development/presets/small/snapshot-v5.zip",
					"db": true,
					"storage": true,
					"mode": "overwrite"
				}
			}
		}
	}`)
	cfg, err := ParseConfig("/tmp/demo", validJSON)
	if err != nil {
		t.Fatalf("valid config failed: %v", err)
	}
	if cfg.Auth.Delivery.Mode != "webhook" || cfg.Worktrees.Presets["small"].Snapshot == "" {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}

	resendJSON := []byte(`{
		"name": "demo-resend",
		"envs": { "local": { "default": true, "port": 4920 } },
		"auth": {
			"enabled": true,
			"delivery": {
				"mode": "resend",
				"from": "Auth <no-reply@example.com>",
				"resend_api_key_env": "MY_RESEND_KEY",
				"resend_api_url": "https://api.resend.com/emails"
			}
		}
	}`)
	resendCfg, err := ParseConfig("/tmp/demo-resend", resendJSON)
	if err != nil {
		t.Fatalf("valid resend config failed: %v", err)
	}
	if resendCfg.Auth.Delivery.Mode != "resend" || resendCfg.Auth.Delivery.From != "Auth <no-reply@example.com>" {
		t.Fatalf("unexpected resend config: %+v", resendCfg.Auth.Delivery)
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{
			name: "webhook without url",
			raw:  `{"name":"demo","auth":{"enabled":true,"delivery":{"mode":"webhook"}}}`,
		},
		{
			name: "resend without from",
			raw:  `{"name":"demo","auth":{"enabled":true,"delivery":{"mode":"resend"}}}`,
		},
		{
			name: "resend with bad api url",
			raw:  `{"name":"demo","auth":{"enabled":true,"delivery":{"mode":"resend","from":"a@b.com","resend_api_url":"ftp://bad"}}}`,
		},
		{
			name: "unknown delivery mode",
			raw:  `{"name":"demo","auth":{"enabled":true,"delivery":{"mode":"carrier_pigeon"}}}`,
		},
		{
			name: "preset path escaping root",
			raw:  `{"name":"demo","worktrees":{"presets":{"bad":{"snapshot":"../escape.zip","db":true}}}}`,
		},
		{
			name: "preset snapshot without db or storage",
			raw:  `{"name":"demo","worktrees":{"presets":{"bad":{"snapshot":"a.zip"}}}}`,
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseConfig("/tmp/demo", []byte(tc.raw)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
