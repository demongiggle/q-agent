package chatgptoauth

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestExchangeValidatedContract(t *testing.T) {
	priv, key := testRSAKey(t)
	now := time.Now()
	const client = "oaiapp_exchange"
	id := signTestIDToken(t, priv, map[string]any{"iss": Issuer, "aud": client, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "sub": "signed-sub", "email": "signed@example.invalid", "nonce": "pending"})
	keys := &JWKS{Keys: map[string]JWK{key.Kid: key}}
	for _, tc := range []struct {
		name, token, scope string
		fetch              bool
		wantErr            string
	}{
		{"signed", id, PlanScope, true, ""},
		{"missing-plan", id, "openid", false, ""},
		{"missing-id", "", "openid", false, "token response did not include an ID token"},
		{"malformed-id", "invalid", PlanScope, false, "ID token must have 3 segments"},
		{"key-fetch-fails", id, PlanScope, true, "fetch JWKS returned 503 Service Unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ClearJWKSCache()
			t.Cleanup(ClearJWKSCache)
			tokenCalls, keyCalls := 0, 0
			do := stubDoer(func(r *http.Request) (*http.Response, error) {
				switch r.URL.String() {
				case TokenEndpoint:
					tokenCalls++
					if r.PostFormValue("code") != "synthetic-code" || r.PostFormValue("code_verifier") != "synthetic-verifier" || r.PostFormValue("grant_type") != "authorization_code" {
						t.Fatal("unexpected exchange form")
					}
					return response(200, fmt.Sprintf(`{"access_token":"synthetic-exchanged","id_token":%q,"scope":%q,"email":"unverified@example.invalid"}`, tc.token, tc.scope)), nil
				case JWKSURI:
					keyCalls++
					if r.Method != http.MethodGet {
						t.Errorf("JWKS method %s", r.Method)
					}
					if tc.name == "key-fetch-fails" {
						return response(503, "synthetic-secret"), nil
					}
					return response(200, fmt.Sprintf(`{"keys":[{"kty":"RSA","kid":%q,"n":%q,"e":"AQAB"}]}`, key.Kid, base64.RawURLEncoding.EncodeToString(key.N.Bytes()))), nil
				default:
					t.Fatalf("unexpected request %s", r.URL)
					return nil, nil
				}
			})
			supplied := keys
			wantKeyCalls := 0
			if tc.fetch {
				supplied = nil
				wantKeyCalls = 1
			}
			got, err := ExchangeValidated(t.Context(), do, supplied, "synthetic-code", "synthetic-verifier", client, CallbackURL(1455), "urn:uuid:host", "pending", now)
			if tokenCalls != 1 || keyCalls != wantKeyCalls {
				t.Fatalf("exchange calls=%d JWKS calls=%d", tokenCalls, keyCalls)
			}
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr || !reflect.DeepEqual(got, Tokens{}) {
					t.Fatalf("returned=%+v err=%v", got, err)
				}
				return
			}
			if got.Subject != "signed-sub" || got.Email != "signed@example.invalid" || got.Issuer != Issuer || got.AccessToken != "synthetic-exchanged" || got.ClientID != client || got.IDToken != id || got.ExtAgentHostID != "urn:uuid:host" || got.TokenType != "Bearer" || got.ExpiresIn != 3600 || !slices.Equal(got.Scopes, []string{tc.scope}) {
				t.Fatalf("unexpected exchanged identity or grant: %+v", got)
			}
			if tc.name == "missing-plan" {
				var disabled *ErrPlanNotEnabled
				if !errors.As(err, &disabled) || !reflect.DeepEqual(disabled.Tokens(), got) || !slices.Equal(disabled.Scopes, got.Scopes) {
					t.Fatalf("plan error=%v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRevokeDiscoveredEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name, doc string
		status    int
		wantErr   string
	}{
		{"revoked", `{"revocation_endpoint":"https://example.invalid/revoke"}`, 200, ""},
		{"discovery-empty", `{}`, 0, "discovery did not advertise a revocation endpoint"},
		{"rejected", `{"revocation_endpoint":"https://example.invalid/revoke"}`, 400, "revocation returned 400 Bad Request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var urls []string
			do := stubDoer(func(r *http.Request) (*http.Response, error) {
				urls = append(urls, r.Method+" "+r.URL.String())
				if r.URL.String() == OpenIDConfiguration {
					return response(200, tc.doc), nil
				}
				if r.PostFormValue("token") != "synthetic&refresh" || r.PostFormValue("client_id") != "oaiapp_test" || r.PostFormValue("token_type_hint") != "refresh_token" {
					t.Fatal("unexpected revocation form")
				}
				return response(tc.status, "synthetic-response-marker"), nil
			})
			err := Revoke(t.Context(), do, "synthetic&refresh", "oaiapp_test")
			want := []string{"GET " + OpenIDConfiguration}
			if tc.status != 0 {
				want = append(want, "POST https://example.invalid/revoke")
			}
			if !slices.Equal(urls, want) || (tc.wantErr == "" && err != nil) || (tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr)) {
				t.Fatalf("requests=%v err=%v", urls, err)
			}
		})
	}
}
