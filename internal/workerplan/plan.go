// Package workerplan is the host plan of a worker bundle: the bindings,
// policies, codecs, durable executions and schedules the CLI projects from
// the compiled graph into the manifest the Rust host serves.
package workerplan

import (
	"encoding/json"
	"net/http"
	"time"

	"scenery.sh/internal/connectionapi"
	"scenery.sh/internal/runtimeapi"
)

type Access = runtimeapi.Access

const (
	ContractSourcePath     = "path"
	ContractSourcePathTail = "path_tail"
	ContractSourceQuery    = "query"
	ContractSourceHeader   = "header"
	ContractSourceCookie   = "cookie"
)

// WorkerServicePlan maps one canonical service to a supervised process.
// The Host, rather than that process, registers its binding contracts.
type WorkerServicePlan struct {
	Address    string
	Module     string
	Runtime    string
	Name       string
	Process    string
	Operations map[string]WorkerOperationPlan
	Clients    map[string]WorkerClientPlan
	Publishers map[string]string `json:",omitempty"`
	Bindings   []WorkerBindingPlan
	Durable    map[string]WorkerDurablePlan
	Schedules  []WorkerSchedulePlan
	Stores     map[string]string
	Egress     *WorkerEgressPlan `json:",omitempty"`
}

// WorkerEgressPlan defines a service's declarative outbound HTTP egress policy
// enforced centrally by the Scenery Host.
type WorkerEgressPlan struct {
	AllowedHosts     []string `json:",omitempty"`
	AllowHTTP        bool     `json:",omitempty"`
	MaxResponseBytes int64    `json:",omitempty"`
	MaxRedirects     *int     `json:",omitempty"`
	TimeoutNanos     int64    `json:",omitempty"`
}

type WorkerEventPlan struct {
	Address             string
	ExternalName        string
	PayloadType         string
	ClientVisible       bool     `json:",omitempty"`
	ClientVisibleFields []string `json:",omitempty"`
	Dedupe              []WorkerKeyField
	Subscriptions       []WorkerEventSubscriptionPlan
}

type WorkerEventSubscriptionPlan struct {
	Address   string
	Service   string
	Operation string
	Execution string
	Policy    ContractHTTPPolicy
}

type WorkerClientPlan struct {
	Binding string
	Enqueue bool
}

type WorkerOperationPlan struct {
	Input    string
	Outcomes map[string]string
	Audit    bool `json:",omitempty"`
}

type WorkerBindingPlan struct {
	Address    string
	Operation  string
	Policy     ContractHTTPPolicy
	HTTP       *WorkerHTTPPlan
	MCP        bool `json:",omitempty"`
	Visibility string
	Delivery   string
	Execution  string
}

type WorkerDurablePlan struct {
	Operation    string
	Process      string `json:",omitempty"`
	Registration ContractDurableRegistration
	Dedupe       []WorkerKeyField
	Concurrency  []WorkerKeyField
	OnFailure    string `json:",omitempty"`
}

type WorkerSchedulePlan struct {
	Address           string
	Operation         string
	Execution         string
	Authorization     string
	Pipeline          string
	Policy            ContractHTTPPolicy
	Input             json.RawMessage
	Timeout           time.Duration
	Every             time.Duration
	Overlap           string
	CatchupMaximumAge time.Duration
}

type WorkerKeyField struct {
	Name string
	Type string
}

type WorkerHTTPPlan struct {
	Method      string
	Path        string
	Access      Access
	TenantParam string `json:",omitempty"`
	PathTail    *ContractPathTail
	Request     ContractRequestSchema
	Responses   map[string]WorkerResponsePlan
}

type WorkerResponsePlan struct {
	Status  int
	Codec   string
	Media   []string
	Body    WorkerResponseValue
	Options ContractResponseOptions
	Stream  bool
	Events  bool
	Headers []WorkerResponseHeader
	Cookies []WorkerResponseCookie
}

type WorkerResponseValue struct {
	Path         []string
	Optional     bool
	DefaultEmpty bool
}

type WorkerResponseHeader struct {
	Name     string
	Encoding string
	Value    WorkerResponseValue
}

type WorkerResponseCookie struct {
	Cookie ContractResponseCookie
	Value  WorkerResponseValue
}

type ContractHTTPPolicy struct {
	// Generated semantic identities are shared by every transport adapter.
	ServiceName                 string
	OperationAddress            string
	BindingAddress              string
	GatewayAddress              string
	CORS                        string
	AllowedOrigins              []string
	Forwarded                   string
	TrustedProxyPrefixes        []string
	MaxRequestHeaderBytes       int64
	MaxResponseBytes            int64
	CompressionAlgorithms       []string
	CompressionThreshold        int64
	TotalInvocationTimeoutNanos int64
	ReadTimeoutNanos            int64
	WriteTimeoutNanos           int64
	IdleTimeoutNanos            int64
	AuthorizationStrategy       string
	AuthorizationRuleCount      int
	AuthorizationRules          []ContractAuthorizationRule
	AuthzCheck                  *ContractAuthzCheck `json:",omitempty"`
	AuthScheme                  string              `json:",omitempty"`
	RateLimit                   *ContractRateLimit  `json:",omitempty"`
	SecurityHeaders             map[string]string   `json:",omitempty"`
	PipelineSteps               []string
	FrameworkGuarantee          string
	TransportStatuses           map[string]int
}

type ContractAuthzCheck struct {
	PolicyAddress string `json:",omitempty"`
	Service       string
	Operation     string
	ResourceKey   string
	Action        string
	CacheTTLNanos int64
	InvalidateOn  []string `json:",omitempty"`
}

type ContractRateLimit struct {
	Bucket        string `json:",omitempty"`
	PerMinute     uint32 `json:",omitempty"`
	Limit         uint32 `json:",omitempty"`
	WindowSeconds uint32 `json:",omitempty"`
	Burst         uint32
	Key           string
}

type ContractAuthorizationRule struct {
	Name       string
	Effect     string
	Expression string
}

type ContractContextMapping struct {
	Source string
	Target string
}

type ContractMultipartPart struct {
	Name           string
	Target         string
	Type           string
	Kind           string
	MediaTypes     []string
	MaxBytes       int64
	Multiple       bool
	Optional       bool
	RetainFilename bool
}

type ContractInputMapping struct {
	Source     string
	Name       string
	Target     string
	Type       string
	Encoding   string
	Optional   bool
	EnumValues []string
}

type ContractBodyMapping struct {
	Codec                    string
	Target                   string
	Type                     string
	Include                  []string
	Except                   []string
	AcceptedMediaTypes       []string
	SupportedContentEncoding []string
	MaxCompressedBytes       int64
	MaxDecompressedBytes     int64
	Fields                   []ContractInputMapping
	MultipartParts           []ContractMultipartPart
	MaxMultipartParts        int
	Staged                   bool `json:",omitempty"`
}

type ContractRequestSchema struct {
	Mappings          []ContractInputMapping
	ContextMappings   []ContractContextMapping
	Body              *ContractBodyMapping
	TransportStatuses map[string]int
}

type ContractResponseOptions struct {
	MaxBytes              int64
	CompressionAlgorithms []string
	CompressionThreshold  int64
	TypeExpression        string
}

type ContractResponseCookie struct {
	Name     string
	Path     string
	Domain   string
	MaxAge   int
	Expires  string
	Secure   bool
	HTTPOnly bool
	SameSite http.SameSite
}

type ContractPathTail struct {
	CanonicalTemplate string
	Name              string
	Target            string
	Type              string
	EmptyCapture      string
	MinimumSegments   int
	Decoding          string
	Guarantee         string
	Precedence        []string
}

type ContractDurableRegistration struct {
	Address                string
	ExternalName           string
	EngineAddress          string
	Service                string
	Revision               uint32
	DefaultTimeout         time.Duration
	DefaultLease           time.Duration
	MaxAttempts            int
	RetryInitial           time.Duration
	RetryMax               time.Duration
	RetryBackoff           float64
	RetryJitter            float64
	RetryOnTimeout         bool
	SuccessRetention       time.Duration
	FailureRetention       time.Duration
	MaxConcurrency         int
	PerKeyConcurrency      int    `json:",omitempty"`
	Fairness               string `json:",omitempty"`
	DeduplicationRetention time.Duration
	DeduplicationConflict  string
}

// ObservabilityConfig selects the endpoints whose logs and traces the host
// records.
type ObservabilityConfig struct {
	Logs    EndpointFilterConfig
	Tracing EndpointFilterConfig
}

type EndpointFilterConfig struct {
	IncludeEndpoints []string
	ExcludeEndpoints []string
}

// FrontendCSPPolicy is one resolved Content-Security-Policy (prod or dev)
// serialized into the worker bundle for the Rust host.
type FrontendCSPPolicy struct {
	Directives map[string][]string `json:"directives"`
	ReportOnly bool                `json:"report_only,omitempty"`
	Nonce      bool                `json:"nonce,omitempty"`
}

// FrontendCSP carries the declarative production CSP and optional development
// override policy for served frontend HTML responses.
type FrontendCSP struct {
	Prod FrontendCSPPolicy  `json:"prod"`
	Dev  *FrontendCSPPolicy `json:"dev,omitempty"`
}

// StorageQuota declares per-tenant byte and object ceilings enforced by the Host.
type StorageQuota struct {
	MaxTenantBytes   int64 `json:",omitempty"`
	MaxTenantObjects int64 `json:",omitempty"`
}

const (
	Public  = runtimeapi.Public
	Auth    = runtimeapi.Auth
	Private = runtimeapi.Private
)

// StandardAuth configures the host's standard authentication. BootstrapSQL,
// when present, is the schema the host applies before it serves.
type StandardAuth struct {
	Enabled           bool
	ErrorRedirectPath string `json:",omitempty"`
	GoogleOAuth       GoogleOAuth
	OIDC              OIDC `json:",omitempty"`
	EmailPassword     EmailPassword
	APIKeys           APIKeys
	Delivery          AuthDelivery `json:",omitempty"`
	Connections       []connectionapi.ProviderConfig
	DevBootstrap      DevBootstrap
	BootstrapSQL      string `json:"bootstrap_sql,omitempty"`
}

type AuthDelivery struct {
	Mode             string `json:",omitempty"`
	WebhookURL       string `json:",omitempty"`
	WebhookSecretEnv string `json:",omitempty"`
	From             string `json:",omitempty"`
	ResendAPIKeyEnv  string `json:",omitempty"`
	ResendAPIURL     string `json:",omitempty"`
}

type GoogleOAuth struct {
	Enabled bool
}

type OIDC struct {
	Enabled bool
}

type EmailPassword struct {
	Enabled bool
}

type APIKeyProfile struct {
	KeyPrefix          string              `json:",omitempty"`
	AllowedScopes      map[string][]string `json:",omitempty"`
	MaxActivePerTenant int                 `json:",omitempty"`
	RevokeRoles        []string            `json:",omitempty"`
	RateLimit          *ContractRateLimit  `json:",omitempty"`
}

type APIKeys struct {
	Enabled            bool
	KeyPrefix          string                   `json:",omitempty"`
	AllowedScopes      map[string][]string      `json:",omitempty"`
	MaxActivePerTenant int                      `json:",omitempty"`
	RevokeRoles        []string                 `json:",omitempty"`
	RateLimit          *ContractRateLimit       `json:",omitempty"`
	Profiles           map[string]APIKeyProfile `json:",omitempty"`
}

type DevBootstrap struct {
	Enabled          bool
	DefaultUserEmail string
	DefaultTenantID  string
}
