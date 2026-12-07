package contract

// EventReceipt identifies the stored event and reports how many jobs it created.
type EventReceipt struct {
	EventID      string `json:"event_id"`
	Event        string `json:"event"`
	Deliveries   int    `json:"deliveries"`
	Deduplicated bool   `json:"deduplicated"`
}

// StagedEventReceipt identifies a staged domain event and its pre-staged
// subscriber deliveries awaiting atomic commit via scenery.CommitStagedEvent.
type StagedEventReceipt struct {
	EventID      string `json:"event_id"`
	Event        string `json:"event"`
	Deliveries   int    `json:"deliveries"`
	Deduplicated bool   `json:"deduplicated"`
	CommitToken  string `json:"commit_token,omitempty"`
	ExpiresAt    string `json:"expires_at,omitempty"`
}
