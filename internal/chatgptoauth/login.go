package chatgptoauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
)

// NewVerifier generates a PKCE code_verifier (43-128 base64url chars).
func NewVerifier() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate PKCE verifier: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// Challenge derives the PKCE code_challenge for a verifier.
func Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// NewState generates a CSRF state value.
func NewState() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate OAuth state: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// NewNonce generates an OIDC nonce for ID-token validation.
func NewNonce() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate OIDC nonce: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// AuthorizeParams builds one authorization attempt. ClientID is either
// DynamicClientID (new account) or the saved issued client ID (returning
// account). AgentNameHint is included only for new registrations.
// IDTokenHint/LoginHint are sent only for returning accounts.
type AuthorizeParams struct {
	ClientID     string
	RedirectURI  string
	State        string
	Nonce        string
	Verifier     string
	HostID       string
	IDTokenHint  string
	LoginHint    string
	IsNewAccount bool
}

// AuthorizeURL builds the browser URL for one attempt.
func AuthorizeURL(p AuthorizeParams) string {
	q := url.Values{}
	q.Set("client_id", p.ClientID)
	if p.IsNewAccount {
		q.Set("agent_name_hint", AgentNameHint)
	}
	if p.HostID != "" {
		q.Set("ext_agent_host_id", p.HostID)
	}
	if !p.IsNewAccount {
		if p.IDTokenHint != "" {
			q.Set("id_token_hint", p.IDTokenHint)
		}
		if p.LoginHint != "" {
			q.Set("login_hint", p.LoginHint)
		}
	}
	q.Set("response_type", "code")
	q.Set("redirect_uri", p.RedirectURI)
	q.Set("scope", Scopes)
	q.Set("resource", Resource)
	q.Set("state", p.State)
	q.Set("nonce", p.Nonce)
	q.Set("code_challenge", Challenge(p.Verifier))
	q.Set("code_challenge_method", "S256")
	return AuthorizeEndpoint + "?" + q.Encode()
}

// CallbackURL returns the loopback callback for a port. Only the port varies.
func CallbackURL(port int) string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", port, CallbackPath)
}

// CallbackResult is the validated loopback/paste-back result.
type CallbackResult struct {
	Code     string
	ClientID string
	Scope    string
	Scopes   []string
}

// ParseCallback extracts the authorization code from the pasted address-bar
// URL. wantState must match the state query value when non-empty. For new
// registrations the callback supplies the issued client_id; on reauthorization
// it may omit client_id, in which case pendingClientID (the ID sent with this
// attempt) is retained. A different supplied client ID is rejected.
func ParseCallback(pasted, wantState, pendingClientID string, isNewAccount bool) (CallbackResult, error) {
	pasted = strings.TrimSpace(pasted)
	if pasted == "" {
		return CallbackResult{}, fmt.Errorf("empty URL; paste the full address-bar URL after approving in the browser")
	}
	u, err := url.Parse(pasted)
	if err != nil {
		return CallbackResult{}, fmt.Errorf("invalid URL: %w", err)
	}
	q := u.Query()
	if msg := q.Get("error"); msg != "" {
		desc := q.Get("error_description")
		if desc != "" {
			return CallbackResult{}, fmt.Errorf("authorization failed: %s (%s)", msg, desc)
		}
		return CallbackResult{}, fmt.Errorf("authorization failed: %s", msg)
	}
	code := q.Get("code")
	if code == "" {
		return CallbackResult{}, fmt.Errorf("no code in URL; approve in the browser first, then paste the full %s?... URL", CallbackURL(PreferredCallbackPort))
	}
	if wantState != "" && q.Get("state") != wantState {
		return CallbackResult{}, fmt.Errorf("state mismatch; the pasted URL is not from this login attempt, run the command again")
	}
	gotClient := q.Get("client_id")
	scopeRaw := q.Get("scope")
	if isNewAccount {
		if gotClient == "" {
			return CallbackResult{}, fmt.Errorf("registration incomplete: callback did not include an issued client_id")
		}
		if gotClient == DynamicClientID {
			return CallbackResult{}, fmt.Errorf("registration incomplete: save the issued client_id, not dynamic_agent_client")
		}
	} else {
		if gotClient == "" {
			gotClient = pendingClientID
		} else if pendingClientID != "" && gotClient != pendingClientID {
			return CallbackResult{}, fmt.Errorf("client mismatch: callback client_id does not match this account's registration")
		}
	}
	return CallbackResult{Code: code, ClientID: gotClient, Scope: scopeRaw, Scopes: splitScope(scopeRaw)}, nil
}
