package postgresdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"scenery.sh/internal/appsdk"
	"scenery.sh/internal/envpolicy"
)

const (
	DriverName               = "pgx"
	MinSupportedMajorVersion = 19
	minSupportedVersionNum   = MinSupportedMajorVersion * 10000
	MaxOpenConnsEnv          = "SCENERY_DB_MAX_OPEN_CONNS"
	MaxIdleConnsEnv          = "SCENERY_DB_MAX_IDLE_CONNS"
	ConnMaxIdleSecsEnv       = "SCENERY_DB_CONN_MAX_IDLE_SECONDS"
	defaultMaxOpenConns      = 10
	defaultMaxIdleConns      = 2
	maxAllowedOpenConns      = 100
)

// ErrUnsupportedVersion is returned when the connected PostgreSQL server is
// older than MinSupportedMajorVersion.
var ErrUnsupportedVersion = errors.New("unsupported PostgreSQL server version")

// ValidateServerVersionNum enforces Scenery's minimum supported PostgreSQL
// major version against the server's `server_version_num` parameter.
func ValidateServerVersionNum(raw string) error {
	trimmed := strings.TrimSpace(raw)
	versionNum, err := strconv.Atoi(trimmed)
	if err != nil || versionNum <= 0 {
		return fmt.Errorf("%w: invalid server_version_num %q (minimum supported is %d)", ErrUnsupportedVersion, trimmed, MinSupportedMajorVersion)
	}
	if versionNum < minSupportedVersionNum {
		return fmt.Errorf("%w %d (minimum supported is %d)", ErrUnsupportedVersion, versionNum/10000, MinSupportedMajorVersion)
	}
	return nil
}

// VerifyConnVersion validates the connected PostgreSQL server's major version
// against MinSupportedMajorVersion using `SHOW server_version_num`.
func VerifyConnVersion(ctx context.Context, conn *pgx.Conn) error {
	if conn == nil {
		return fmt.Errorf("postgres connection is nil")
	}
	var raw string
	if err := conn.QueryRow(ctx, "SHOW server_version_num").Scan(&raw); err != nil {
		return fmt.Errorf("verify PostgreSQL server version: %w", err)
	}
	return ValidateServerVersionNum(raw)
}

// PoolLimitsFromEnv resolves per-pool PostgreSQL connection limits supplied by
// the Scenery Host's deployment-wide connection budget (or explicit overrides).
func PoolLimitsFromEnv() (maxOpen, maxIdle int, maxIdleTime time.Duration) {
	maxOpen = defaultMaxOpenConns
	if raw := strings.TrimSpace(envpolicy.Get(MaxOpenConnsEnv)); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			maxOpen = min(parsed, maxAllowedOpenConns)
		}
	}
	maxIdle = min(defaultMaxIdleConns, maxOpen)
	if raw := strings.TrimSpace(envpolicy.Get(MaxIdleConnsEnv)); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			maxIdle = min(parsed, maxOpen)
		}
	}
	maxIdleTime = 5 * time.Minute
	if raw := strings.TrimSpace(envpolicy.Get(ConnMaxIdleSecsEnv)); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			maxIdleTime = time.Duration(parsed) * time.Second
		}
	}
	return maxOpen, maxIdle, maxIdleTime
}

func Open(ctx context.Context, rawURL string) (*sql.DB, error) {
	if _, err := ParseURL(rawURL); err != nil {
		return nil, err
	}
	config, err := tracedConnectionConfig(rawURL)
	if err != nil {
		return nil, err
	}
	maxOpen, maxIdle, maxIdleTime := PoolLimitsFromEnv()
	db := stdlib.OpenDB(*config, stdlib.OptionAfterConnect(VerifyConnVersion))
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(maxIdleTime)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func tracedConnectionConfig(rawURL string) (*pgx.ConnConfig, error) {
	config, err := pgx.ParseConfig(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, err
	}
	config.Tracer = queryTracer{}
	return config, nil
}

type suppressQueryTraceKey struct{}

// withSuppressedQueryTrace returns a context that skips queryTracer spans for
// internal pool housekeeping (such as search_path switching or DEALLOCATE ALL).
func withSuppressedQueryTrace(ctx context.Context) context.Context {
	return context.WithValue(ctx, suppressQueryTraceKey{}, true)
}

// pgx invokes these hooks for database/sql Exec, Query and prepared statements,
// including transaction queries. QueryEnd runs when rows close or are exhausted.
// The lightweight host bridge is a no-op outside a Scenery runtime.
type queryTracer struct{}

func (queryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if suppressed, _ := ctx.Value(suppressQueryTraceKey{}).(bool); suppressed {
		return ctx
	}
	if host := appsdk.CurrentHost(); host != nil {
		return host.TraceDBQueryStart(ctx, data.SQL, len(data.Args))
	}
	return ctx
}

func (queryTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if suppressed, _ := ctx.Value(suppressQueryTraceKey{}).(bool); suppressed {
		return
	}
	if host := appsdk.CurrentHost(); host != nil {
		rows := int64(-1)
		if data.CommandTag.String() != "" {
			rows = data.CommandTag.RowsAffected()
		}
		host.TraceDBQueryEnd(ctx, data.CommandTag.String(), rows, data.Err)
	}
}

func ParseURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "postgres", "postgresql":
	default:
		return nil, fmt.Errorf("postgres URL must use postgres or postgresql scheme")
	}
	if u.Host == "" {
		return nil, fmt.Errorf("postgres URL must include a host")
	}
	if strings.Trim(u.Path, "/") == "" {
		return nil, fmt.Errorf("postgres URL must include a database name")
	}
	return u, nil
}

func RedactURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "<redacted>"
	}
	if u.User != nil {
		if name := u.User.Username(); name != "" {
			u.User = url.UserPassword(name, "xxxxx")
		} else {
			u.User = url.UserPassword("xxxxx", "xxxxx")
		}
	}
	return u.String()
}
