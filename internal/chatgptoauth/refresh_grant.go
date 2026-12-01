package chatgptoauth

import (
	"context"
	"fmt"
	"net/url"
	"time"
)

// Refresh swaps a refresh token for new tokens. issuedClientID is the saved
// client for this token set (never dynamic_agent_client); scope is omitted to
// retain the grant.
func Refresh(ctx context.Context, do Doer, refreshToken, issuedClientID string) (Tokens, error) {
	return RefreshWithHost(ctx, do, refreshToken, issuedClientID, "", Tokens{})
}

// RefreshWithHost preserves identity/host metadata across rotation. prev
// supplies fallback subject/email/client/host/id-token when the refresh reply
// omits them. A replacement refresh token is stored; when the reply omits it
// the previous value is retained. Granted scopes and expiry are replaced
// together with the tokens.
func RefreshWithHost(ctx context.Context, do Doer, refreshToken, issuedClientID, hostID string, prev Tokens) (Tokens, error) {
	if refreshToken == "" {
		return Tokens{}, fmt.Errorf("no refresh token; run `q-agent login chatgpt` again")
	}
	if issuedClientID == "" || issuedClientID == DynamicClientID {
		return Tokens{}, fmt.Errorf("refresh requires the saved issued client_id; run `q-agent login chatgpt` again")
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", issuedClientID)
	form.Set("refresh_token", refreshToken)
	form.Set("resource", Resource)
	reply, err := postForm(ctx, do, form)
	if err != nil {
		return Tokens{}, err
	}
	if reply.RefreshToken == "" {
		reply.RefreshToken = refreshToken
	}
	savedAt := time.Now()
	host := hostID
	if host == "" {
		host = prev.ExtAgentHostID
	}
	subject := prev.Subject
	email := prev.Email
	issuer := prev.Issuer
	idToken := prev.IDToken
	if reply.IDToken != "" {
		idToken = reply.IDToken
	}
	if idToken != "" {
		if claims, err := decodeIDTokenClaims(idToken); err == nil {
			if claims.Subject != "" {
				subject = claims.Subject
			}
			if claims.Email != "" {
				email = claims.Email
			} else if reply.Email != "" {
				email = reply.Email
			}
			if claims.Issuer != "" {
				issuer = claims.Issuer
			}
		} else if reply.Email != "" && email == "" {
			email = reply.Email
		}
	} else if reply.Email != "" && email == "" {
		email = reply.Email
	}
	t := tokensFromReply(tokenReply{
		AccessToken:  reply.AccessToken,
		RefreshToken: reply.RefreshToken,
		ExpiresIn:    reply.ExpiresIn,
		TokenType:    reply.TokenType,
		Scope:        reply.Scope,
		IDToken:      idToken,
		Email:        email,
	}, issuedClientID, host, subject, email, issuer, savedAt)
	if len(t.Scopes) == 0 && len(prev.Scopes) > 0 && reply.Scope == "" {
		// Omit-scope refresh retains the grant; keep the previous grant list
		// only when the endpoint returned no scope value at all.
		t.Scopes = append([]string(nil), prev.Scopes...)
	}
	if t.Subject == "" {
		t.Subject = prev.Subject
	}
	if t.AccountID == "" {
		t.AccountID = accountIDFor(reply, prev.AccountID)
		if t.AccountID == "" {
			t.AccountID = t.Subject
		}
	}
	redactTokens(t)
	return t, nil
}
