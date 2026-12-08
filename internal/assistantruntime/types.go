// Package assistantruntime owns the provider-neutral lifecycle and helper
// boundary for Scenery assistants. It deliberately depends only on the
// private assistantcontrol messages; provider adapters live below this
// package and are never imported here.
package assistantruntime

import (
	"encoding/json"
	"errors"
)

// RequestMetadata is the negotiated control identity carried by every typed
// runtime request. The concrete helper turns it into the current private
// control envelope at the protocol boundary; provider-facing code never needs
// to construct that envelope directly.
type RequestMetadata struct {
	RequestID          string
	AssistantAddress   string
	RuntimeRevision    string
	CapabilityRevision string
	Principal          string
	ConversationDigest string
}

// StartRequest begins a conversation and its first run.
type StartRequest struct {
	RequestMetadata
	RunID   string
	Message string
	Data    json.RawMessage
}

// StartResult contains the durable private session and public conversation
// identity negotiated by the helper.
type StartResult struct {
	ConversationID    string
	PrivateSessionID  string
	ContinuationToken string
	RunID             string
}

// TurnRequest submits a turn to an existing private session.
type TurnRequest struct {
	RequestMetadata
	PrivateSessionID  string
	ContinuationToken string
	RunID             string
	Message           string
	Data              json.RawMessage
}

// TurnResult identifies the accepted run and its continuation cursor.
type TurnResult struct {
	PrivateSessionID  string
	ContinuationToken string
	RunID             string
}

// StreamRequest resumes the private event stream strictly after After.
type StreamRequest struct {
	RequestMetadata
	PrivateSessionID  string
	ContinuationToken string
	After             uint64
}

// ApprovalRequest resolves one pending capability approval.
type ApprovalRequest struct {
	RequestMetadata
	PrivateSessionID  string
	ContinuationToken string
	RunID             string
	ApprovalID        string
	Decision          string
}

// CancelRequest cancels one non-terminal run.
type CancelRequest struct {
	RequestMetadata
	PrivateSessionID  string
	ContinuationToken string
	RunID             string
}

type Health struct {
	Ready              bool
	RuntimeRevision    string
	CapabilityRevision string
	Status             string
	Detail             string
}

type Info struct {
	Kind               string
	SchemaRevision     string
	AssistantAddress   string
	RuntimeRevision    string
	CapabilityRevision string
	ControlProtocol    string
	MCPProtocol        string
}

// RuntimeState is intentionally small and stable. A crashed or unavailable
// helper is never reported as ready.
type RuntimeState string

const (
	StateStarting    RuntimeState = "starting"
	StateReady       RuntimeState = "ready"
	StateUnavailable RuntimeState = "unavailable"
	StateCrashed     RuntimeState = "crashed"
)

var (
	ErrUnavailable      = errors.New("assistant helper unavailable")
	ErrStopped          = errors.New("assistant helper stopped")
	ErrRevisionMismatch = errors.New("assistant helper revision mismatch")
	ErrMalformedEvent   = errors.New("malformed private assistant event")
	ErrInvalidRequest   = errors.New("invalid assistant control request")
)
