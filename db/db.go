package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"

	"scenery.sh/datasource"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/postgresdb"
	"scenery.sh/internal/postgresname"
)

var (
	poolsMu      sync.Mutex
	pools        = map[string]*sql.DB{}
	poolBaseKeys = map[string]string{}
	basePools    = map[string]*postgresdb.SharedPool{}
	basePoolRefs = map[string]int{}

	getEnv = envpolicy.Get
)

// OpenSQL resolves a service's SQL pool and wraps it in a branch-aware
// datasource.SQL handle. When an invocation context carries an active dev/test
// branch override (`X-Scenery-Test-Branch`), queries transparently execute
// against the isolated branch database with the service's search_path.
func OpenSQL(ctx context.Context, service ...string) (datasource.SQL, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resolved, err := resolveDatabaseURL(service...)
	if err != nil {
		return nil, err
	}
	base, err := getPoolForURL(ctx, resolved.URL, resolved.Service, resolved.Schema, resolved.Source)
	if err != nil {
		return nil, err
	}
	return &branchableSQL{
		base:    base,
		service: resolved.Service,
		schema:  resolved.Schema,
	}, nil
}

func getPoolForURL(ctx context.Context, rawURL, service, schema, source string) (*sql.DB, error) {
	poolsMu.Lock()
	defer poolsMu.Unlock()
	if pool := pools[rawURL]; pool != nil {
		return pool, nil
	}
	if _, err := postgresdb.ParseURL(rawURL); err != nil {
		return nil, fmt.Errorf("scenery db: service %q schema %q must use a postgres:// or postgresql:// URL from %s or DATABASE_URL: %w", service, schema, source, err)
	}
	if baseURL, searchPath, ok := postgresdb.SplitSearchPath(rawURL); ok {
		shared := basePools[baseURL]
		if shared == nil {
			var err error
			shared, err = postgresdb.OpenSharedPool(ctx, baseURL)
			if err != nil {
				return nil, fmt.Errorf("scenery db: open Postgres database for service %q schema %q from %s: %w", service, schema, source, err)
			}
			basePools[baseURL] = shared
		}
		pool := shared.OpenSchemaDB(searchPath)
		pools[rawURL] = pool
		poolBaseKeys[rawURL] = baseURL
		basePoolRefs[baseURL]++
		return pool, nil
	}
	pool, err := postgresdb.Open(ctx, rawURL)
	if err != nil {
		return nil, fmt.Errorf("scenery db: open Postgres database for service %q schema %q from %s: %w", service, schema, source, err)
	}
	pools[rawURL] = pool
	return pool, nil
}

type branchableSQL struct {
	base    *sql.DB
	service string
	schema  string
}

func (b *branchableSQL) target(ctx context.Context) (*sql.DB, error) {
	branchBase := postgresdb.TestBranchURLFromContext(ctx)
	if branchBase == "" {
		return b.base, nil
	}
	branchURL, err := postgresdb.ServiceURL(branchBase, b.schema)
	if err != nil {
		return nil, err
	}
	return getPoolForURL(ctx, branchURL, b.service, b.schema, "test_branch")
}

func (b *branchableSQL) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	db, err := b.target(ctx)
	if err != nil {
		return nil, err
	}
	return db.ExecContext(ctx, query, args...)
}

func (b *branchableSQL) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	db, err := b.target(ctx)
	if err != nil {
		return nil, err
	}
	return db.PrepareContext(ctx, query)
}

func (b *branchableSQL) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	db, err := b.target(ctx)
	if err != nil {
		return nil, err
	}
	return db.QueryContext(ctx, query, args...)
}

func (b *branchableSQL) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	db, err := b.target(ctx)
	if err != nil {
		canceledCtx, cancel := context.WithCancelCause(ctx)
		cancel(err)
		return b.base.QueryRowContext(canceledCtx, "SELECT 1")
	}
	return db.QueryRowContext(ctx, query, args...)
}

func (b *branchableSQL) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	db, err := b.target(ctx)
	if err != nil {
		return nil, err
	}
	return db.BeginTx(ctx, opts)
}

func Get(ctx context.Context, service ...string) (*sql.DB, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resolved, err := resolveDatabaseURL(service...)
	if err != nil {
		return nil, err
	}
	return getPoolForURL(ctx, resolved.URL, resolved.Service, resolved.Schema, resolved.Source)
}

func Close(service ...string) error {
	resolved, err := resolveDatabaseURL(service...)
	if err != nil {
		return err
	}
	poolsMu.Lock()
	defer poolsMu.Unlock()
	pool := pools[resolved.URL]
	delete(pools, resolved.URL)
	var closeErr error
	if pool != nil {
		closeErr = pool.Close()
	}
	if baseURL, ok := poolBaseKeys[resolved.URL]; ok {
		delete(poolBaseKeys, resolved.URL)
		basePoolRefs[baseURL]--
		if basePoolRefs[baseURL] <= 0 {
			if shared := basePools[baseURL]; shared != nil {
				shared.Close()
			}
			delete(basePools, baseURL)
			delete(basePoolRefs, baseURL)
		}
	}
	return closeErr
}

type resolvedDatabaseURL struct {
	Service string
	Schema  string
	URL     string
	Source  string
}

func resolveDatabaseURL(service ...string) (resolvedDatabaseURL, error) {
	database, err := postgresdb.DecodeRegistry(getEnv(postgresdb.RegistryEnv))
	if err != nil {
		return resolvedDatabaseURL{}, fmt.Errorf("scenery db: invalid %s SQL supply", postgresdb.RegistryEnv)
	}
	name := ""
	if len(service) > 0 {
		name = strings.TrimSpace(service[0])
	}
	if name == "" {
		services := database.Schemas
		if len(services) > 1 {
			services = nil
			for _, binding := range database.Schemas {
				if binding.Name != "scenery" {
					services = append(services, binding)
				}
			}
		}
		if len(services) != 1 {
			return resolvedDatabaseURL{}, fmt.Errorf("scenery db: database service name is required when %d SQL bindings are supplied", len(services))
		}
		name = services[0].Name
	}
	for _, binding := range database.Schemas {
		if binding.Name == name {
			return resolvedDatabaseURL{Service: name, Schema: binding.Schema, URL: binding.URL, Source: postgresdb.RegistryEnv}, nil
		}
	}
	if len(database.Schemas) > 0 {
		return resolvedDatabaseURL{}, fmt.Errorf("scenery db: database service %q is not in the compiled SQL bindings", name)
	}
	// An explicitly named standalone caller supplies an endpoint directly. No
	// app config or declaration discovery is involved; generated runtimes have
	// already supplied the exact compiled bindings above.
	schema, err := postgresname.SchemaNameFor(name)
	if err != nil {
		return resolvedDatabaseURL{}, fmt.Errorf("scenery db: invalid SQL binding %q: %w", name, err)
	}
	serviceEnv := postgresname.ServiceDatabaseURLEnv(name)
	appEnv := "DATABASE_URL"
	endpoint, err := postgresdb.ResolveServiceEndpoint(schema, strings.TrimSpace(getEnv(serviceEnv)), strings.TrimSpace(getEnv(appEnv)))
	if err != nil {
		return resolvedDatabaseURL{}, fmt.Errorf("scenery db: service %q schema %q requires a valid PostgreSQL URL in %s", name, schema, appEnv)
	}
	if endpoint.URL == "" {
		return resolvedDatabaseURL{}, fmt.Errorf("scenery db: service %q schema %q database URL is not configured; set %s or %s", name, schema, serviceEnv, appEnv)
	}
	source := serviceEnv
	if endpoint.FromBaseURL {
		source = appEnv
	}
	return resolvedDatabaseURL{Service: name, Schema: schema, URL: endpoint.URL, Source: source}, nil
}
