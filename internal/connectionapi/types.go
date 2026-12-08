// Package connectionapi owns the credential-free connection values shared by
// the public SDK, canonical configuration and runtime host composition.
package connectionapi

// ProviderConfig selects trusted endpoints and permission policy. Credentials
// are environment inputs in the existing configuration store, never declarations.
type ProviderConfig struct {
	ID            string   `json:"id"`
	Preset        string   `json:"preset,omitempty"`
	Protocol      string   `json:"protocol,omitempty"`
	Issuer        string   `json:"issuer,omitempty"`
	AuthorizeURL  string   `json:"authorize_url,omitempty"`
	TokenURL      string   `json:"token_url,omitempty"`
	RevokeURL     string   `json:"revoke_url,omitempty"`
	JWKSURL       string   `json:"jwks_url,omitempty"`
	AccountURL    string   `json:"account_url,omitempty"`
	SubjectField  string   `json:"subject_field,omitempty"`
	EmailField    string   `json:"email_field,omitempty"`
	ClientAuth    string   `json:"client_auth,omitempty"`
	Resource      string   `json:"resource,omitempty"`
	AllowedScopes []string `json:"allowed_scopes"`
}
