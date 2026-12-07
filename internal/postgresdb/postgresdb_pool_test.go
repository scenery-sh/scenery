package postgresdb

import (
	"testing"
	"time"
)

func TestPoolLimitsFromEnv(t *testing.T) {
	t.Setenv(MaxOpenConnsEnv, "")
	t.Setenv(MaxIdleConnsEnv, "")
	t.Setenv(ConnMaxIdleSecsEnv, "")
	open, idle, idleTime := PoolLimitsFromEnv()
	if open != 10 || idle != 2 || idleTime != 5*time.Minute {
		t.Fatalf("unexpected defaults: open=%d idle=%d idleTime=%v", open, idle, idleTime)
	}

	t.Setenv(MaxOpenConnsEnv, "3")
	t.Setenv(MaxIdleConnsEnv, "5")
	t.Setenv(ConnMaxIdleSecsEnv, "120")
	open, idle, idleTime = PoolLimitsFromEnv()
	if open != 3 || idle != 3 || idleTime != 2*time.Minute {
		t.Fatalf("expected clamped limits open=3 idle=3 idleTime=2m, got open=%d idle=%d idleTime=%v", open, idle, idleTime)
	}

	t.Setenv(MaxOpenConnsEnv, "500")
	open, _, _ = PoolLimitsFromEnv()
	if open != maxAllowedOpenConns {
		t.Fatalf("expected upper clamp %d, got %d", maxAllowedOpenConns, open)
	}
}
