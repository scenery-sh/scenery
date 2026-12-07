package workerabi

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const (
	Version              = 1
	ReadyPath            = "/worker/v1/ready"
	InvokePath           = "/worker/v1/invoke"
	CancelPath           = "/worker/v1/cancel"
	CapabilityPrefix     = "/host/v1/"
	ContractHeader       = "X-Worker-Contract"
	ImplementationHeader = "X-Worker-Implementation"
	ScopeHeader          = "X-Worker-Scope"
	StreamSizeHeader     = "X-Worker-Stream-Size"
	StreamFieldHeader    = "X-Worker-Stream-Field"
	StreamMediaType      = "application/vnd.worker.stream"
	ObjectMediaType      = "application/vnd.worker.object"
	EventsMediaType      = "application/vnd.worker.events"
	MaxMetadataBytes     = 32 << 20
	MaxStreamedBodyBytes = 2 << 30
)

type Identity struct {
	ABI                    int    `json:"abi"`
	Service                string `json:"service"`
	ContractRevision       string `json:"contract_revision"`
	ImplementationRevision string `json:"implementation_revision"`
}

// StagedObjectRef describes an HTTP upload body streamed directly into Host
// staging storage rather than buffered in RAM and base64-encoded into JSON.
type StagedObjectRef struct {
	StagingID   string `json:"staging_id"`
	Store       string `json:"store,omitempty"`
	TenantID    string `json:"tenant_id,omitempty"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
	Filename    string `json:"filename,omitempty"`
}

type InvocationContext struct {
	InvocationID     string           `json:"invocation_id"`
	Scope            string           `json:"scope"`
	Generation       uint64           `json:"generation"`
	ContractRevision string           `json:"contract_revision"`
	Principal        string           `json:"principal,omitempty"`
	TenantID         string           `json:"tenant_id,omitempty"`
	Traceparent      string           `json:"traceparent,omitempty"`
	Deadline         *time.Time       `json:"deadline,omitempty"`
	Locale           string           `json:"locale,omitempty"`
	ExecutionID      string           `json:"execution_id,omitempty"`
	Metadata         json.RawMessage  `json:"metadata,omitempty"`
	StagedObject     *StagedObjectRef `json:"staged_object,omitempty"`
}

type Invocation struct {
	Service   string            `json:"service"`
	Operation string            `json:"operation"`
	Binding   string            `json:"binding,omitempty"`
	Mode      string            `json:"mode"`
	Context   InvocationContext `json:"context"`
	Input     json.RawMessage   `json:"input"`
}

// CancelRequest asks a worker to cancel an active invocation with a typed cause.
type CancelRequest struct {
	Scope string `json:"scope"`
	Cause string `json:"cause"`
}

const (
	NotSent = "not_sent"
	Unknown = "unknown"
)

// ErrImplementation means an attested worker reported a failed handler.
var ErrImplementation = errors.New("worker implementation failed")

// DeliveryError reports an invocation for which no attested outcome arrived.
type DeliveryError struct {
	Delivery string
	Cause    error
}

func (e *DeliveryError) Error() string {
	return fmt.Sprintf("worker invocation %s: %v", e.Delivery, e.Cause)
}

func (e *DeliveryError) Unwrap() error { return e.Cause }
