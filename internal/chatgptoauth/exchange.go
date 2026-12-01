package chatgptoauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func splitScope(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	return strings.Fields(raw)
}

type tokenReply struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	IDToken      string `json:"id_token"`
	AccountID    string `json:"account_id"`
	Email        string `json:"email"`
}

// ErrInvalidGrant marks a stale/rotated code or refresh token. Callers should
// discard the code and start a fresh authorization with the retained issued
// client ID.
type ErrInvalidGrant struct{ msg string }

func (e *ErrInvalidGrant) Error() string { return e.msg }

func isInvalidGrantMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "invalid_grant")
}

func postForm(ctx context.Context, do Doer, form url.Values) (tokenReply, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenReply{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := do.Do(req)
	if err != nil {
		return tokenReply{}, fmt.Errorf("token endpoint: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("token endpoint returned %s: %s", resp.Status, strings.TrimSpace(string(data)))
		if isInvalidGrantMessage(string(data)) {
			return tokenReply{}, &ErrInvalidGrant{msg: msg}
		}
		return tokenReply{}, fmt.Errorf("%s", msg)
	}
	var reply tokenReply
	if err := json.Unmarshal(data, &reply); err != nil {
		return tokenReply{}, fmt.Errorf("token endpoint returned invalid JSON")
	}
	if reply.AccessToken == "" {
		return tokenReply{}, fmt.Errorf("token endpoint returned no access token")
	}
	return reply, nil
}

// AccountIDFromAccessToken extracts the ChatGPT account identifier from the
// access-token JWT claims. The token endpoint sometimes omits the top-level
// account_id; the JWT itself may carry it. Returns "" when the token
// is opaque or carries no recognized claim. Retained for legacy files; new
// SIWC identity is the validated ID-token sub plus issued client_id.
func AccountIDFromAccessToken(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	payload := parts[1]
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		// Lenient fallback: padded encoding.
		raw, err = base64.URLEncoding.DecodeString(payload)
		if err != nil {
			return ""
		}
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return ""
	}
	for _, key := range []string{"chatgpt_account_id", "account_id", "accountId", "chatgpt-account-id"} {
		if v, ok := claims[key]; ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	// Some issuers nest the account under an auth object or a namespaced
	// claim URI. Search one level deep for the same keys.
	for _, v := range claims {
		obj, ok := v.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"chatgpt_account_id", "account_id", "accountId"} {
			if s, ok := obj[key].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

// accountIDFor prefers the token endpoint's top-level account_id, then falls
// back to the access-token (and id-token) JWT claims, then to the previously
// stored value so rotations never blank a known account.
func accountIDFor(reply tokenReply, fallback string) string {
	if reply.AccountID != "" {
		return reply.AccountID
	}
	if id := AccountIDFromAccessToken(reply.AccessToken); id != "" {
		return id
	}
	if reply.IDToken != "" {
		if id := AccountIDFromAccessToken(reply.IDToken); id != "" {
			return id
		}
	}
	return fallback
}

// tokensFromReply builds the SIWC credential record. savedAt is when the app
// received the token response; granted scopes come from the space-separated
// scope value. subject/email/issuer come from the validated ID token.
func tokensFromReply(reply tokenReply, issuedClientID, hostID, subject, email, issuer string, savedAt time.Time) Tokens {
	if savedAt.IsZero() {
		savedAt = time.Now()
	}
	expires := reply.ExpiresIn
	if expires <= 0 {
		expires = 3600
	}
	tokenType := reply.TokenType
	if tokenType == "" {
		tokenType = "Bearer"
	}
	scopes := splitScope(reply.Scope)
	savedUTC := savedAt.UTC().Format(time.RFC3339)
	account := accountIDFor(reply, subject)
	return Tokens{
		Email:          email,
		Issuer:         issuer,
		Subject:        subject,
		ClientID:       issuedClientID,
		ExtAgentHostID: hostID,
		IDToken:        reply.IDToken,
		AccessToken:    reply.AccessToken,
		RefreshToken:   reply.RefreshToken,
		TokenType:      tokenType,
		ExpiresIn:      expires,
		Scopes:         scopes,
		SavedAt:        savedUTC,
		ExpiresAt:      savedAt.Add(time.Duration(expires) * time.Second).Unix(),
		AccountID:      account,
	}
}

// Exchange swaps an authorization code plus PKCE verifier for stored tokens.
// issuedClientID is the client ID from the callback (never
// dynamic_agent_client); redirectURI must exactly match the authorize request.
func Exchange(ctx context.Context, do Doer, code, verifier, issuedClientID, redirectURI string) (Tokens, time.Time, error) {
	return ExchangeWithHost(ctx, do, code, verifier, issuedClientID, redirectURI, "")
}

// ExchangeWithHost is Exchange plus the stable host ID to persist.
func ExchangeWithHost(ctx context.Context, do Doer, code, verifier, issuedClientID, redirectURI, hostID string) (Tokens, time.Time, error) {
	if issuedClientID == "" || issuedClientID == DynamicClientID {
		return Tokens{}, time.Time{}, fmt.Errorf("exchange requires the issued client_id from the callback, not dynamic_agent_client")
	}
	if redirectURI == "" {
		return Tokens{}, time.Time{}, fmt.Errorf("exchange requires the same redirect_uri as the authorization request")
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", issuedClientID)
	form.Set("redirect_uri", redirectURI)
	form.Set("code", code)
	form.Set("code_verifier", verifier)
	form.Set("resource", Resource)
	reply, err := postForm(ctx, do, form)
	if err != nil {
		return Tokens{}, time.Time{}, err
	}
	savedAt := time.Now()
	t := tokensFromReply(reply, issuedClientID, hostID, "", reply.Email, "", savedAt)
	redactTokens(t)
	return t, savedAt, nil
}

// ExchangeValidated combines Exchange with ID-token validation and plan-scope
// enforcement. It verifies the returned ID token against JWKS (issuer,
// audience=issued client, expiry, nonce), derives subject/email/issuer from
// the validated claims, and rebuilds the credential with that identity. A
// valid ID token without the plan scope keeps the sign-in but reports it as
// disabled via ErrPlanNotEnabled.
func ExchangeValidated(ctx context.Context, do Doer, jwks *JWKS, code, verifier, issuedClientID, redirectURI, hostID, nonce string, now time.Time) (Tokens, error) {
	tokens, savedAt, err := ExchangeWithHost(ctx, do, code, verifier, issuedClientID, redirectURI, hostID)
	if err != nil {
		return Tokens{}, err
	}
	if tokens.IDToken == "" {
		return Tokens{}, fmt.Errorf("token response did not include an ID token")
	}
	if jwks == nil {
		fetched, err := FetchJWKS(ctx, do)
		if err != nil {
			return Tokens{}, err
		}
		jwks = fetched
	}
	claims, err := VerifyIDToken(tokens.IDToken, issuedClientID, nonce, jwks, now)
	if err != nil {
		return Tokens{}, err
	}
	final := tokensFromReply(tokenReply{
		AccessToken:  tokens.AccessToken,
		RefreshToken: tokens.RefreshToken,
		ExpiresIn:    tokens.ExpiresIn,
		TokenType:    tokens.TokenType,
		Scope:        strings.Join(tokens.Scopes, " "),
		IDToken:      tokens.IDToken,
		Email:        tokens.Email,
	}, issuedClientID, hostID, claims.Subject, claims.Email, claims.Issuer, savedAt)
	redactTokens(final)
	if !final.HasPlanScope() {
		return final, &ErrPlanNotEnabled{Scopes: final.Scopes, tokens: final}
	}
	return final, nil
}

// ErrPlanNotEnabled marks a successful OAuth exchange whose granted scopes
// lack chatgpt.tokens.use.direct. The sign-in is retained but plan usage is
// disabled; the caller should offer re-consent or another billing path.
type ErrPlanNotEnabled struct {
	Scopes []string
	tokens Tokens
}

func (e *ErrPlanNotEnabled) Error() string {
	return "chatgpt plan use isn't enabled (missing chatgpt.tokens.use.direct); re-authorize with the full scope set or configure another billing path"
}

// Tokens returns the retained sign-in without plan permission.
func (e *ErrPlanNotEnabled) Tokens() Tokens { return e.tokens }
