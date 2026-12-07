package auth

import (
	"context"
	"embed"
	"fmt"
	"strings"
	"sync"
	"time"

	"scenery.sh/internal/appsdk"
	authdb "scenery.sh/internal/authdb"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/postgresdb"
)

//go:embed db/gen/schema.sql
var standardAuthSchema embed.FS

// StandardSchemaSQL returns the standard-auth schema for deployment hosts.
func StandardSchemaSQL() (string, error) {
	data, err := standardAuthSchema.ReadFile("db/gen/schema.sql")
	return string(data), err
}

const standardAuthInitializationTimeout = 30 * time.Second

type standardAuthInitCall struct {
	done chan struct{}
	svc  *Service
	err  error
}

var openStandardAuthPool = postgresdb.Open

var standardAuthState struct {
	mu       sync.Mutex
	enabled  bool
	svc      *Service
	inFlight *standardAuthInitCall
}

// UseStandard lets a worker read the records of the host's standard
// authentication: CurrentUser, CurrentMembership and MembershipOf. The host
// owns the authentication endpoints, sessions and schema.
func UseStandard() {
	standardAuthState.mu.Lock()
	standardAuthState.enabled = true
	standardAuthState.mu.Unlock()
}

func standardAuthEnabled() bool {
	standardAuthState.mu.Lock()
	defer standardAuthState.mu.Unlock()
	return standardAuthState.enabled
}

func standardAuthService(ctx context.Context) (*Service, error) {
	standardAuthState.mu.Lock()
	if standardAuthState.svc != nil {
		svc := standardAuthState.svc
		standardAuthState.mu.Unlock()
		return svc, nil
	}
	if call := standardAuthState.inFlight; call != nil {
		standardAuthState.mu.Unlock()
		select {
		case <-call.done:
			return call.svc, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &standardAuthInitCall{done: make(chan struct{})}
	standardAuthState.inFlight = call
	standardAuthState.mu.Unlock()

	var svc *Service
	var err error
	defer func() {
		if err == nil && svc == nil {
			err = fmt.Errorf("standard auth database initialization failed")
		}
		standardAuthState.mu.Lock()
		if err == nil && svc != nil {
			standardAuthState.svc = svc
		}
		call.svc = svc
		call.err = err
		if standardAuthState.inFlight == call {
			standardAuthState.inFlight = nil
		}
		close(call.done)
		standardAuthState.mu.Unlock()
	}()

	// Standard auth is process state. A canceled first request must not poison
	// database initialization for the lifetime of the process, and transient
	// open failures must remain retryable by subsequent calls.
	initCtx, cancel := standardAuthInitializationContext(ctx)
	defer cancel()

	databaseURL := strings.TrimSpace(envpolicy.Get("DATABASE_URL"))
	if databaseURL == "" {
		err = fmt.Errorf("standard auth database URL is not configured (DATABASE_URL)")
		return nil, err
	}
	authURL, err := postgresdb.ServiceURL(databaseURL, "scenery")
	if err != nil {
		err = fmt.Errorf("standard auth database URL must be postgres:// or postgresql://: %w", err)
		return nil, err
	}
	pool, err := openStandardAuthPool(initCtx, authURL)
	if err != nil {
		err = fmt.Errorf("connect standard auth database: %w", err)
		return nil, err
	}
	svc = &Service{db: pool, query: authdb.New(pool), now: time.Now}
	if host := appsdk.CurrentHost(); host != nil {
		host.MarkServiceInitialized("auth", func(context.Context) {
			_ = pool.Close()
		})
	}
	return svc, nil
}

func standardAuthInitializationContext(requestCtx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(requestCtx), standardAuthInitializationTimeout)
}
