package scenery

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"strings"

	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
	"scenery.sh/runtime/shared"
)

type AppMetadata = shared.AppMetadata
type Environment = shared.Environment
type Request = shared.Request
type Span = appsdk.Span

const (
	CloudLocal      = shared.CloudLocal
	CloudProduction = shared.CloudProduction
)

func Meta() *AppMetadata {
	return appsdk.Metadata()
}

func CurrentRequest() *Request {
	return appsdk.CurrentRequest()
}

// StartSpan starts an application-owned child span beneath the current request.
func StartSpan(ctx context.Context, name string) (context.Context, *Span) {
	return appsdk.StartSpan(ctx, name)
}

// TraceHTTPTransport gives a custom HTTP transport the same automatic tracing
// as the default client. Without a linked runtime it returns the transport unchanged.
func TraceHTTPTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if host := appsdk.CurrentHost(); host != nil {
		return host.TraceHTTPTransport(base)
	}
	return base
}

// CancelJob cancels a queued or running durable job belonging to the current
// service. Returns true if the job transitioned to canceled.
func CancelJob(ctx context.Context, executionID string) (bool, error) {
	host := appsdk.CurrentHost()
	if host == nil {
		return false, appsdk.ErrNoHost
	}
	return host.CancelDurableJob(ctx, executionID)
}

// ReportProgress publishes a live progress update (stage, 0..1 fraction, and
// optional JSON metadata) for the currently executing durable job.
func ReportProgress(ctx context.Context, stage string, progress float64, meta any) error {
	host := appsdk.CurrentHost()
	if host == nil {
		return appsdk.ErrNoHost
	}
	return host.ReportDurableProgress(ctx, stage, progress, meta)
}

// SQLRowQuerier is satisfied by *sql.Tx and *sql.DB so staged durable jobs and
// domain events can be committed atomically inside a caller's SQL transaction.
type SQLRowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// CommitStagedJob atomically promotes a staged durable job to queued inside tx.
// If tx rolls back, the job stays staged, never executes, and expires. When
// receipt.Deduplicated is true, the job was already committed earlier and
// CommitStagedJob is a no-op.
func CommitStagedJob(ctx context.Context, tx SQLRowQuerier, receipt StagedJobReceipt) error {
	if receipt.Deduplicated {
		return nil
	}
	if tx == nil {
		return errs.B().Code(errs.InvalidArgument).Msg("transaction is required to commit staged job").Err()
	}
	if strings.TrimSpace(receipt.Service) == "" || strings.TrimSpace(receipt.ExecutionID) == "" || strings.TrimSpace(receipt.CommitToken) == "" {
		return errs.B().Code(errs.InvalidArgument).Msg("staged job receipt is incomplete").Err()
	}
	sum := sha256.Sum256([]byte(receipt.CommitToken))
	tokenHash := hex.EncodeToString(sum[:])
	var promoted bool
	if err := tx.QueryRowContext(ctx,
		`SELECT scenery.commit_staged_job($1, $2, $3)`,
		receipt.Service, receipt.ExecutionID, tokenHash,
	).Scan(&promoted); err != nil {
		return err
	}
	if !promoted {
		return errs.B().Code(errs.FailedPrecondition).Msg("staged job could not be committed (expired, already committed, or invalid token)").Err()
	}
	return nil
}

// CommitStagedEvent atomically publishes a staged domain event and promotes all
// of its pre-staged subscriber durable jobs to queued inside tx. If tx rolls
// back, neither the event nor its subscriber jobs become visible. When
// receipt.Deduplicated is true, CommitStagedEvent is a no-op.
func CommitStagedEvent(ctx context.Context, tx SQLRowQuerier, receipt StagedEventReceipt) error {
	if receipt.Deduplicated {
		return nil
	}
	if tx == nil {
		return errs.B().Code(errs.InvalidArgument).Msg("transaction is required to commit staged event").Err()
	}
	if strings.TrimSpace(receipt.EventID) == "" || strings.TrimSpace(receipt.CommitToken) == "" {
		return errs.B().Code(errs.InvalidArgument).Msg("staged event receipt is incomplete").Err()
	}
	sum := sha256.Sum256([]byte(receipt.CommitToken))
	tokenHash := hex.EncodeToString(sum[:])
	var promoted int
	if err := tx.QueryRowContext(ctx,
		`SELECT scenery.commit_staged_event($1, $2)`,
		receipt.EventID, tokenHash,
	).Scan(&promoted); err != nil {
		return err
	}
	if promoted < 0 {
		return errs.B().Code(errs.FailedPrecondition).Msg("staged event could not be committed (expired, already committed, or invalid token)").Err()
	}
	return nil
}

// WakeDurable signals the Host to wake durable job consumers immediately after
// a SQL transaction containing CommitStagedJob commits.
func WakeDurable(ctx context.Context) error {
	host := appsdk.CurrentHost()
	if host == nil {
		return appsdk.ErrNoHost
	}
	return host.WakeDurable(ctx)
}

// WakeEvent signals the Host after a SQL transaction containing
// CommitStagedEvent commits, waking durable consumers and propagating cached
// authorization invalidations and live tenant notifications.
func WakeEvent(ctx context.Context, receipt StagedEventReceipt) error {
	if receipt.Deduplicated {
		return nil
	}
	host := appsdk.CurrentHost()
	if host == nil {
		return appsdk.ErrNoHost
	}
	return host.WakeEvent(ctx, receipt.Event, receipt.EventID)
}
