// Package audit provides typed helpers for workers to record and query
// tenant-scoped audit events backed by the Scenery Host (`/host/v1/audit`).
package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
)

const (
	CategoryApp  = "app"
	CategoryAuth = "auth"

	OutcomeSuccess = "success"
	OutcomeFailure = "failure"
	OutcomeDenied  = "denied"
	OutcomeError   = "error"
)

// Event is a unified audit log record returned by the Host.
type Event struct {
	ID             string         `json:"id"`
	TenantID       string         `json:"tenant_id"`
	ActorID        string         `json:"actor_id"`
	ActorType      string         `json:"actor_type"`
	ImpersonatorID string         `json:"impersonator_id,omitempty"`
	SessionID      string         `json:"session_id,omitempty"`
	Category       string         `json:"category"`
	Action         string         `json:"action"`
	ResourceType   string         `json:"resource_type,omitempty"`
	ResourceID     string         `json:"resource_id,omitempty"`
	Outcome        string         `json:"outcome"`
	Service        string         `json:"service,omitempty"`
	Operation      string         `json:"operation,omitempty"`
	RequestID      string         `json:"request_id,omitempty"`
	TraceID        string         `json:"trace_id,omitempty"`
	ClientIP       string         `json:"client_ip,omitempty"`
	UserAgent      string         `json:"user_agent,omitempty"`
	Metadata       map[string]any `json:"metadata,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
}

// RecordInput describes an audit event to write via POST /host/v1/audit.
// When called inside an authenticated request, TenantID and ActorID are
// derived automatically from the Host invocation principal unless an operator
// scope explicitly overrides them.
type RecordInput struct {
	TenantID     string         `json:"tenant_id,omitempty"`
	ActorID      string         `json:"actor_id,omitempty"`
	ActorType    string         `json:"actor_type,omitempty"`
	Category     string         `json:"category,omitempty"`
	Action       string         `json:"action"`
	ResourceType string         `json:"resource_type,omitempty"`
	ResourceID   string         `json:"resource_id,omitempty"`
	Outcome      string         `json:"outcome,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	ClientIP     string         `json:"client_ip,omitempty"`
}

// Query filters tenant-scoped audit records via GET /host/v1/audit.
type Query struct {
	TenantID     string
	Category     string
	Action       string
	ActorID      string
	ResourceType string
	ResourceID   string
	Outcome      string
	Since        *time.Time
	Until        *time.Time
	Limit        int
	Cursor       string
	Offset       int
}

// Page is a paginated slice of audit events ordered newest-first.
type Page struct {
	Events     []Event `json:"events"`
	HasMore    bool    `json:"has_more"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

// Record writes a structured tenant-scoped audit event via the Scenery Host.
func Record(ctx context.Context, input RecordInput) (Event, error) {
	input.Action = strings.TrimSpace(input.Action)
	if input.Action == "" {
		return Event{}, errs.B().Code(errs.InvalidArgument).Msg("audit action is required").Err()
	}
	if input.Category == CategoryAuth {
		return Event{}, errs.B().Code(errs.PermissionDenied).Msg("audit category 'auth' is reserved for internal auth writers").Err()
	}
	if input.Category != "" && input.Category != CategoryApp {
		return Event{}, errs.B().Code(errs.InvalidArgument).Msg("audit category must be 'app'").Err()
	}
	if store, ok := testStoreFromContext(ctx); ok {
		return store.record(input), nil
	}
	host := appsdk.CurrentHost()
	if host == nil {
		return Event{}, errs.B().Code(errs.Unavailable).Msg("audit capability requires the scenery runtime").Err()
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return Event{}, errs.B().Code(errs.InvalidArgument).Msg("marshal audit event").Cause(err).Err()
	}
	raw, err := host.RecordAuditEvent(ctx, payload)
	if err != nil {
		return Event{}, err
	}
	var event Event
	if err := json.Unmarshal(raw, &event); err != nil {
		return Event{}, errs.B().Code(errs.Internal).Msg("decode audit event response").Cause(err).Err()
	}
	return event, nil
}

// List queries tenant-scoped audit events via the Scenery Host.
func List(ctx context.Context, query Query) (Page, error) {
	if query.Category != "" && query.Category != CategoryApp && query.Category != CategoryAuth {
		return Page{}, errs.B().Code(errs.InvalidArgument).Msg("audit category must be 'app' or 'auth'").Err()
	}
	if query.Cursor != "" && query.Offset > 0 {
		return Page{}, errs.B().Code(errs.InvalidArgument).Msg("cursor and offset cannot be combined").Err()
	}
	if store, ok := testStoreFromContext(ctx); ok {
		return store.list(query), nil
	}
	host := appsdk.CurrentHost()
	if host == nil {
		return Page{}, errs.B().Code(errs.Unavailable).Msg("audit capability requires the scenery runtime").Err()
	}
	raw, err := host.QueryAuditEvents(ctx, encodeQuery(query))
	if err != nil {
		return Page{}, err
	}
	var page Page
	if err := json.Unmarshal(raw, &page); err != nil {
		return Page{}, errs.B().Code(errs.Internal).Msg("decode audit query response").Cause(err).Err()
	}
	return page, nil
}

func encodeQuery(query Query) string {
	params := url.Values{}
	set := func(key, value string) {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			params.Set(key, trimmed)
		}
	}
	set("tenant_id", query.TenantID)
	set("category", query.Category)
	set("action", query.Action)
	set("actor_id", query.ActorID)
	set("resource_type", query.ResourceType)
	set("resource_id", query.ResourceID)
	set("outcome", query.Outcome)
	if query.Since != nil && !query.Since.IsZero() {
		params.Set("since", query.Since.UTC().Format(time.RFC3339Nano))
	}
	if query.Until != nil && !query.Until.IsZero() {
		params.Set("until", query.Until.UTC().Format(time.RFC3339Nano))
	}
	if query.Limit > 0 {
		params.Set("limit", strconv.Itoa(query.Limit))
	}
	set("cursor", query.Cursor)
	if query.Offset > 0 {
		params.Set("offset", strconv.Itoa(query.Offset))
	}
	return params.Encode()
}

type testStoreKey struct{}

// TestStore is an in-memory audit store for unit tests running outside the
// Scenery Host.
type TestStore struct {
	mu     sync.Mutex
	seq    int
	events []Event
}

// NewTestStore creates an empty in-memory audit store for unit tests.
func NewTestStore() *TestStore {
	return &TestStore{}
}

// WithTestStore attaches store to ctx so Record and List run in-process without
// requiring the Scenery Host.
func WithTestStore(ctx context.Context, store *TestStore) context.Context {
	return context.WithValue(ctx, testStoreKey{}, store)
}

func testStoreFromContext(ctx context.Context) (*TestStore, bool) {
	if ctx == nil {
		return nil, false
	}
	store, ok := ctx.Value(testStoreKey{}).(*TestStore)
	return store, ok && store != nil
}

func (s *TestStore) record(input RecordInput) Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	category := input.Category
	if category == "" {
		category = CategoryApp
	}
	outcome := input.Outcome
	if outcome == "" {
		outcome = OutcomeSuccess
	}
	actorType := input.ActorType
	if actorType == "" {
		actorType = "user"
	}
	event := Event{
		ID:           fmt.Sprintf("aud_test_%d", s.seq),
		TenantID:     strings.TrimSpace(input.TenantID),
		ActorID:      strings.TrimSpace(input.ActorID),
		ActorType:    actorType,
		Category:     category,
		Action:       input.Action,
		ResourceType: strings.TrimSpace(input.ResourceType),
		ResourceID:   strings.TrimSpace(input.ResourceID),
		Outcome:      outcome,
		ClientIP:     strings.TrimSpace(input.ClientIP),
		Metadata:     input.Metadata,
		CreatedAt:    time.Now().UTC(),
	}
	s.events = append(s.events, event)
	return event
}

func (s *TestStore) list(query Query) Page {
	s.mu.Lock()
	defer s.mu.Unlock()
	var matched []Event
	for i := len(s.events) - 1; i >= 0; i-- {
		ev := s.events[i]
		if query.TenantID != "" && ev.TenantID != query.TenantID {
			continue
		}
		if query.Category != "" && ev.Category != query.Category {
			continue
		}
		if query.Action != "" && ev.Action != query.Action {
			continue
		}
		if query.ActorID != "" && ev.ActorID != query.ActorID {
			continue
		}
		if query.ResourceType != "" && ev.ResourceType != query.ResourceType {
			continue
		}
		if query.ResourceID != "" && ev.ResourceID != query.ResourceID {
			continue
		}
		if query.Outcome != "" && ev.Outcome != query.Outcome {
			continue
		}
		if query.Since != nil && ev.CreatedAt.Before(*query.Since) {
			continue
		}
		if query.Until != nil && ev.CreatedAt.After(*query.Until) {
			continue
		}
		matched = append(matched, ev)
	}
	limit := query.Limit
	if limit <= 0 {
		limit = 50
	}
	start := query.Offset
	if start > len(matched) {
		start = len(matched)
	}
	end := start + limit
	hasMore := false
	if end < len(matched) {
		hasMore = true
	} else {
		end = len(matched)
	}
	return Page{
		Events:  matched[start:end],
		HasMore: hasMore,
	}
}
