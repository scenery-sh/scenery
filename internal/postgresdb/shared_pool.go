package postgresdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// SharedPool multiplexes logical per-schema *sql.DB handles over a single
// physical pgxpool.Pool for one base PostgreSQL DSN (without search_path).
// Packed Go worker processes hosting many services use this so all schemas
// share one connection ceiling instead of multiplying pools per service.
type SharedPool struct {
	pool     *pgxpool.Pool
	mu       sync.Mutex
	lastPath map[*pgx.Conn]string
}

// SplitSearchPath extracts the search_path query parameter from a PostgreSQL
// URL and returns the canonical base URL with search_path removed. Returns
// ok=false if rawURL is invalid or carries a search_path that cannot be safely
// multiplexed with set_config.
func SplitSearchPath(rawURL string) (baseURL, searchPath string, ok bool) {
	u, err := ParseURL(rawURL)
	if err != nil {
		return "", "", false
	}
	copied := *u
	values, err := url.ParseQuery(copied.RawQuery)
	if err != nil {
		return "", "", false
	}
	searchPath = strings.TrimSpace(values.Get("search_path"))
	if searchPath != "" && !validMultiplexedSearchPath(searchPath) {
		return "", "", false
	}
	values.Del("search_path")
	copied.RawQuery = values.Encode()
	return copied.String(), searchPath, true
}

func validMultiplexedSearchPath(path string) bool {
	if strings.ContainsAny(path, ";'\"\x00\r\n") {
		return false
	}
	parts := strings.Split(path, ",")
	for _, part := range parts {
		ident := strings.TrimSpace(part)
		if ident == "" {
			return false
		}
		for _, r := range ident {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '$' {
				continue
			}
			return false
		}
	}
	return len(parts) > 0
}

// OpenSharedPool opens one bounded physical pgxpool.Pool for baseURL (with
// search_path stripped), enforcing PostgreSQL >= 19 and process pool limits.
func OpenSharedPool(ctx context.Context, baseURL string) (*SharedPool, error) {
	if _, err := ParseURL(baseURL); err != nil {
		return nil, err
	}
	poolCfg, err := pgxpool.ParseConfig(strings.TrimSpace(baseURL))
	if err != nil {
		return nil, err
	}
	maxOpen, _, maxIdleTime := PoolLimitsFromEnv()
	poolCfg.MaxConns = int32(maxOpen)
	poolCfg.MinConns = 0
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = maxIdleTime
	poolCfg.ConnConfig.Tracer = queryTracer{}

	shared := &SharedPool{
		lastPath: make(map[*pgx.Conn]string),
	}
	poolCfg.AfterConnect = func(connectCtx context.Context, conn *pgx.Conn) error {
		return VerifyConnVersion(withSuppressedQueryTrace(connectCtx), conn)
	}
	poolCfg.BeforeClose = func(conn *pgx.Conn) {
		shared.forgetConn(conn)
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(withSuppressedQueryTrace(ctx)); err != nil {
		pool.Close()
		return nil, err
	}
	shared.pool = pool
	return shared, nil
}

// OpenSchemaDB returns a standard *sql.DB bound to searchPath on top of this
// shared physical pool. Idle connections stay in the underlying pgxpool.Pool
// (sql.DB max idle is 0) so every schema shares one physical connection limit.
func (s *SharedPool) OpenSchemaDB(searchPath string) *sql.DB {
	connector := &schemaPoolConnector{
		shared:     s,
		base:       stdlib.GetPoolConnector(s.pool),
		searchPath: strings.TrimSpace(searchPath),
	}
	db := sql.OpenDB(connector)
	db.SetMaxIdleConns(0)
	return db
}

// Close shuts down the underlying physical pgxpool.Pool.
func (s *SharedPool) Close() {
	if s == nil || s.pool == nil {
		return
	}
	s.pool.Close()
}

func (s *SharedPool) forgetConn(conn *pgx.Conn) {
	s.mu.Lock()
	delete(s.lastPath, conn)
	s.mu.Unlock()
}

func (s *SharedPool) ensureSearchPath(ctx context.Context, conn *pgx.Conn, want string) error {
	s.mu.Lock()
	prev, seen := s.lastPath[conn]
	s.mu.Unlock()
	if seen && prev == want {
		return nil
	}

	housekeepingCtx := withSuppressedQueryTrace(ctx)
	if seen {
		// Clear prepared statements cached under the previous schema so identical
		// unqualified SQL strings cannot resolve against stale table OIDs.
		if err := conn.DeallocateAll(housekeepingCtx); err != nil {
			return fmt.Errorf("clear prepared statements before switching search_path: %w", err)
		}
	}
	if want != "" {
		if _, err := conn.Exec(housekeepingCtx, "SELECT set_config('search_path', $1, false)", want); err != nil {
			return fmt.Errorf("set search_path %q: %w", want, err)
		}
	} else if seen {
		if _, err := conn.Exec(housekeepingCtx, "RESET search_path"); err != nil {
			return fmt.Errorf("reset search_path: %w", err)
		}
	}

	s.mu.Lock()
	s.lastPath[conn] = want
	s.mu.Unlock()
	return nil
}

type schemaPoolConnector struct {
	shared     *SharedPool
	base       driver.Connector
	searchPath string
}

func (c *schemaPoolConnector) Connect(ctx context.Context) (driver.Conn, error) {
	dc, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	stdlibConn, ok := dc.(*stdlib.Conn)
	if !ok {
		_ = dc.Close()
		return nil, errors.New("postgresdb: unexpected non-pgx driver connection")
	}
	pgxConn := stdlibConn.Conn()
	if err := c.shared.ensureSearchPath(ctx, pgxConn, c.searchPath); err != nil {
		c.shared.forgetConn(pgxConn)
		// Close the underlying physical connection before releasing so pgxpool
		// discards it instead of returning a connection in an unknown state.
		_ = pgxConn.Close(withSuppressedQueryTrace(context.Background()))
		_ = dc.Close()
		return nil, err
	}
	return dc, nil
}

func (c *schemaPoolConnector) Driver() driver.Driver {
	return c.base.Driver()
}
