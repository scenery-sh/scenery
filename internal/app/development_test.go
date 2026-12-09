package app

import (
	"encoding/json"
	"testing"
	"time"
)

func TestDevelopmentConfigValidationAndSerialization(t *testing.T) {
	valid := Config{
		Name: "app",
		Envs: map[string]EnvConfig{"local": {Default: true}},
		Development: DevelopmentConfig{
			WorkerMode:        "monolith",
			WorkerIdleTimeout: "10m",
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid development config, got %v", err)
	}
	if !valid.Development.DevMonolith() {
		t.Fatal("expected DevMonolith() = true")
	}
	if got := valid.Development.WorkerIdleTimeoutDuration(); got != 10*time.Minute {
		t.Fatalf("WorkerIdleTimeoutDuration() = %v, want 10m", got)
	}
	raw, err := json.Marshal(valid)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	var roundtrip Config
	if err := json.Unmarshal(raw, &roundtrip); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if roundtrip.Development != valid.Development {
		t.Fatalf("roundtrip = %+v, want %+v", roundtrip.Development, valid.Development)
	}

	badMode := Config{Name: "app", Development: DevelopmentConfig{WorkerMode: "bogus"}}
	if err := badMode.Validate(); err == nil {
		t.Fatal("expected invalid worker_mode to fail validation")
	}
	badTimeout := Config{Name: "app", Development: DevelopmentConfig{WorkerIdleTimeout: "-5s"}}
	if err := badTimeout.Validate(); err == nil {
		t.Fatal("expected non-positive worker_idle_timeout to fail validation")
	}

	badBuildMode := Config{Name: "app", Envs: map[string]EnvConfig{"local": {Default: true}}, Build: BuildConfig{WorkerMode: "monolith"}}
	if err := badBuildMode.Validate(); err == nil {
		t.Fatal("expected build.worker_mode=monolith to fail validation")
	}

	defaultCfg := Config{Name: "app", Envs: map[string]EnvConfig{"local": {Default: true}}}
	if got := defaultCfg.EffectiveGoWorkerMode("development"); got != "packed" {
		t.Fatalf("default dev mode = %q, want packed", got)
	}
	if got := defaultCfg.EffectiveGoWorkerMode("artifact"); got != "packed" {
		t.Fatalf("default artifact mode = %q, want packed", got)
	}

	isolatedBuildCfg := Config{
		Name:        "app",
		Envs:        map[string]EnvConfig{"local": {Default: true}},
		Build:       BuildConfig{WorkerMode: "isolated"},
		Development: DevelopmentConfig{WorkerMode: "monolith"},
	}
	if err := isolatedBuildCfg.Validate(); err != nil {
		t.Fatalf("expected valid build/dev worker_mode pair, got %v", err)
	}
	if got := isolatedBuildCfg.EffectiveGoWorkerMode("development"); got != "monolith" {
		t.Fatalf("dev override mode = %q, want monolith", got)
	}
	if got := isolatedBuildCfg.EffectiveGoWorkerMode("artifact"); got != "isolated" {
		t.Fatalf("artifact mode = %q, want isolated", got)
	}
}
