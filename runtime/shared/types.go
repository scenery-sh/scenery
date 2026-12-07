package shared

import (
	"net/http"
	"reflect"
	"time"
)

type Environment struct {
	Name  string
	Type  EnvironmentType
	Cloud CloudProvider
}

// IsProduction reports whether the runtime is executing in production mode.
func (e Environment) IsProduction() bool {
	return e.Type == EnvProduction
}

// IsLocal reports whether the runtime is a local development or test runtime.
func (e Environment) IsLocal() bool {
	return e.Cloud == CloudLocal && e.Type != EnvProduction
}

type AppMetadata struct {
	AppID        string
	BaseAppID    string
	RuntimeAppID string
	SessionID    string
	APIBaseURL   string
	Environment  Environment
}

type EnvironmentType string

const (
	EnvProduction  EnvironmentType = "production"
	EnvDevelopment EnvironmentType = "development"
	EnvEphemeral   EnvironmentType = "ephemeral"
	EnvLocal       EnvironmentType = "local"
	EnvTest        EnvironmentType = "test"
)

type CloudProvider string

const (
	CloudAWS        CloudProvider = "aws"
	CloudGCP        CloudProvider = "gcp"
	CloudAzure      CloudProvider = "azure"
	CloudLocal      CloudProvider = "local"
	CloudProduction CloudProvider = "production"
)

type RequestType string

const (
	None         RequestType = "none"
	APICall      RequestType = "api-call"
	InternalCall RequestType = "internal-call"
	RawAPICall   RequestType = "raw-api-call"
	DurableCall  RequestType = "durable-call"
)

type APIDesc struct {
	RequestType  reflect.Type
	ResponseType reflect.Type
	Raw          bool
	Exposed      bool
	AuthRequired bool
}

type PathParam struct {
	Name  string
	Value string
}

type PathParams []PathParam

func (p PathParams) Get(name string) string {
	for _, item := range p {
		if item.Name == name {
			return item.Value
		}
	}
	return ""
}

type Request struct {
	Type          RequestType
	Started       time.Time
	InvocationID  string
	TraceID       string
	CallerBinding string
	ExecutionID   string
	Deployment    string
	Locale        string
	Deadline      time.Time
	API           *APIDesc
	Service       string
	Endpoint      string
	Path          string
	PathParams    PathParams
	Method        string
	Headers       http.Header
	Payload       any

	// CronIdempotencyKey is set when the current request was triggered by a cron job.
	CronIdempotencyKey string
}

// DurableRun identifies a started durable task run.
type DurableRun struct {
	ID        string
	Service   string
	TaskName  string
	State     string
	DedupeKey string
}
