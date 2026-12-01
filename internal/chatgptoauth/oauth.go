// Package chatgptoauth implements the Sign in with ChatGPT login used by
// `q-agent login chatgpt`.
//
// Flow follows the open-source token-sharing sign-in documented at
// https://developers.openai.com/siwc/token-sharing-open-source/sign-in :
//
//	q-agent starts a 127.0.0.1 loopback listener -> opens the browser at
//	https://auth.openai.com/api/accounts/authorize -> browser returns to the
//	loopback callback with code + issued client_id -> q-agent exchanges the
//	code (with the same redirect_uri and resource) for tokens, validates the
//	ID token, checks granted chatgpt.tokens.use.direct, and stores the
//	credential record with 0600 file rules.
//
// First-time registration uses client_id=dynamic_agent_client with
// agent_name_hint and ext_agent_host_id. The callback returns the issued
// client_id (oaiapp_...), which is saved and reused for later sign-ins.
// dynamic_agent_client is never saved or used for token exchange.
package chatgptoauth

import (
	"net/http"
	"strings"
	"time"

	"q-agent/internal/redaction"
)

const (
	// DynamicClientID is the first-time registration entrypoint. It is never
	// saved as the connection's issued ID and never used for token exchange.
	DynamicClientID = "dynamic_agent_client"
	// AgentNameHint is this app's actual name, sent only on initial dynamic
	// registration. The user can rename the agent before approval; it is
	// display metadata, not identity.
	AgentNameHint = "q-agent"
	// AuthorizeEndpoint is the browser entry point.
	AuthorizeEndpoint = "https://auth.openai.com/api/accounts/authorize"
	// TokenEndpoint exchanges and refreshes tokens.
	TokenEndpoint = "https://auth.openai.com/api/accounts/oauth/token"
	// Issuer is the expected ID-token issuer.
	Issuer = "https://auth.openai.com"
	// JWKSURI publishes the ID-token signing keys.
	JWKSURI = "https://auth.openai.com/.well-known/jwks.json"
	// OpenIDConfiguration advertises issuer, endpoints, and revocation.
	OpenIDConfiguration = "https://auth.openai.com/.well-known/openid-configuration"
	// Resource is the OAuth resource for ChatGPT plan usage.
	Resource = "https://api.openai.com/v1"
	// PlanScope gates ChatGPT plan usage. A valid ID token alone does not
	// authorize inference.
	PlanScope = "chatgpt.tokens.use.direct"
	// Scopes is the complete requested scope set: identity plus plan usage.
	Scopes = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
	// CallbackPath is the only path that may be used; only the port varies.
	CallbackPath = "/auth/callback"
	// PreferredCallbackPort is tried first for the loopback listener.
	PreferredCallbackPort = 1455
	// DefaultPath is used when chatgpt.oauth_path is unset.
	DefaultPath = "~/.config/q-agent/chatgpt-oauth.json"
	// DefaultHostPath persists this host's ext_agent_host_id.
	DefaultHostPath = "~/.config/q-agent/chatgpt-host-id"
)

// refreshMargin triggers a refresh before the access token actually dies so a
// long model call does not race expiry.
const refreshMargin = 5 * time.Minute

// Doer posts token HTTP requests. *http.Client satisfies it, as does the llm
// HTTPDoer (both use *net/http.Request/Response).
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// Tokens is the persisted SIWC credential record. ExpiresAt and AccountID are
// retained for existing callers: ExpiresAt mirrors SavedAt+ExpiresIn, and
// AccountID mirrors Subject (validated ID-token sub).
type Tokens struct {
	Email          string   `json:"email,omitempty"`
	Issuer         string   `json:"issuer,omitempty"`
	Subject        string   `json:"subject,omitempty"`
	ClientID       string   `json:"client_id,omitempty"`
	ExtAgentHostID string   `json:"ext_agent_host_id,omitempty"`
	IDToken        string   `json:"id_token,omitempty"`
	AccessToken    string   `json:"access_token"`
	RefreshToken   string   `json:"refresh_token,omitempty"`
	TokenType      string   `json:"token_type,omitempty"`
	ExpiresIn      int64    `json:"expires_in,omitempty"`
	Scopes         []string `json:"scopes,omitempty"`
	SavedAt        string   `json:"saved_at,omitempty"`
	ExpiresAt      int64    `json:"expires_at,omitempty"`
	AccountID      string   `json:"account_id,omitempty"`
}

// Expiry returns when the access token dies.
func (t Tokens) Expiry() time.Time {
	if t.SavedAt != "" && t.ExpiresIn > 0 {
		if saved, err := time.Parse(time.RFC3339, t.SavedAt); err == nil {
			return saved.Add(time.Duration(t.ExpiresIn) * time.Second)
		}
	}
	if t.ExpiresAt != 0 {
		return time.Unix(t.ExpiresAt, 0)
	}
	return time.Time{}
}

// Expired reports whether the access token is unusable.
func (t Tokens) Expired(now time.Time) bool {
	if t.AccessToken == "" {
		return true
	}
	exp := t.Expiry()
	if exp.IsZero() {
		return true
	}
	return !now.Before(exp)
}

// NeedsRefresh reports whether the token should be refreshed proactively.
func (t Tokens) NeedsRefresh(now time.Time) bool {
	if t.AccessToken == "" || t.RefreshToken == "" {
		return true
	}
	exp := t.Expiry()
	if exp.IsZero() {
		return true
	}
	return !now.Add(refreshMargin).Before(exp)
}

// HasPlanScope reports whether the granted scopes authorize ChatGPT plan use.
func (t Tokens) HasPlanScope() bool {
	for _, s := range t.Scopes {
		if s == PlanScope {
			return true
		}
	}
	return false
}

// Identity returns the validated account identity (sub), falling back to the
// legacy account field.
func (t Tokens) Identity() string {
	if t.Subject != "" {
		return t.Subject
	}
	return t.AccountID
}

// IsLegacy reports a pre-SIWC credential without an issued client record.
// Legacy files predate dynamic_agent_client registration, ID-token hints, and
// resource-bound plan scopes and must re-login.
func (t Tokens) IsLegacy() bool {
	return t.ClientID == "" || t.IDToken == "" || !strings.HasPrefix(t.ClientID, "oaiapp_")
}

// redactTokens registers current secrets in the process-wide redaction
// registry so Policies created before a refresh (Runtime, Store, live
// output) still mask the rotated values on every sink.
func redactTokens(t Tokens) {
	if t.AccessToken != "" || t.RefreshToken != "" || t.IDToken != "" {
		redaction.AddSecrets(t.AccessToken, t.RefreshToken, t.IDToken)
	}
}
