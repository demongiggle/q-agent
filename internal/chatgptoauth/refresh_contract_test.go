package chatgptoauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Body: io.NopCloser(strings.NewReader(body))}
}

func credentialBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRefreshDecisions(t *testing.T) {
	const access = "synthetic-original-access"
	const refresh = "synthetic-original-refresh"
	for _, tc := range []struct {
		name, stale string
		valid       bool // Use the proactive entry point.
		expiry      time.Duration
		calls       int
	}{
		{"fresh", "", true, time.Hour, 0},
		{"near-expiry", "", true, time.Minute, 1},
		{"rotated", "rejected", false, time.Hour, 0},
		{"rotated-near-expiry", "rejected", false, time.Minute, 1},
		{"same-access", access, false, time.Hour, 1},
		{"empty-stale-access", "", false, time.Hour, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "oauth.json")
			old := siwcTokens(access, refresh, time.Now().Add(tc.expiry))
			writeTokens(t, path, old)
			before := credentialBytes(t, path)
			calls := 0
			do := stubDoer(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != http.MethodPost || r.URL.String() != TokenEndpoint || r.PostFormValue("grant_type") != "refresh_token" || r.PostFormValue("refresh_token") != refresh || r.PostFormValue("client_id") != old.ClientID || r.PostFormValue("resource") != Resource || r.PostForm.Has("scope") {
					t.Fatal("unexpected refresh request")
				}
				return response(200, `{"access_token":"synthetic-rotated-access","expires_in":7200}`), nil
			})
			var got Tokens
			var err error
			if tc.valid {
				got, err = GetValidTokens(t.Context(), do, path)
			} else {
				got, err = RefreshAndSaveWithStale(t.Context(), do, path, tc.stale)
			}
			if err != nil || calls != tc.calls {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			want := old
			if tc.calls == 0 {
				if !bytes.Equal(before, credentialBytes(t, path)) {
					t.Fatal("rewrote reusable credential")
				}
			} else {
				want.AccessToken = "synthetic-rotated-access"
				want.ExpiresIn = 7200
				saved, err := time.Parse(time.RFC3339, got.SavedAt)
				if err != nil || saved.Before(time.Now().Add(-time.Minute)) || saved.After(time.Now()) {
					t.Fatalf("saved_at=%q", got.SavedAt)
				}
				want.SavedAt = got.SavedAt
				want.ExpiresAt = saved.Add(2 * time.Hour).Unix()
			}
			disk, err := Load(path)
			if err != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(disk, want) {
				t.Fatalf("returned=%+v stored=%+v want=%+v err=%v", got, disk, want, err)
			}
		})
	}
}

var refreshEntryPoints = []struct {
	name string
	run  func(context.Context, Doer, string) (Tokens, error)
}{
	{"GetValidTokens", GetValidTokens},
	{"RefreshAndSaveWithStale", func(ctx context.Context, d Doer, path string) (Tokens, error) {
		return RefreshAndSaveWithStale(ctx, d, path, "synthetic-original-access")
	}},
}

func TestRefreshOutcomes(t *testing.T) {
	const advice = "run `q-agent login chatgpt` again"
	for _, entry := range refreshEntryPoints {
		for _, outcome := range []string{"missing-refresh", "invalid-grant", "invalid-json", "no-plan-scope", "save-failure", "legacy"} {
			t.Run(entry.name+"/"+outcome, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "oauth.json")
				old := siwcTokens("synthetic-original-access", "synthetic-original-refresh", time.Now().Add(time.Minute))
				if outcome == "missing-refresh" {
					old.RefreshToken = ""
				}
				if outcome == "legacy" {
					old.ClientID = ""
				}
				writeTokens(t, path, old)
				before := credentialBytes(t, path)
				calls := 0
				do := stubDoer(func(r *http.Request) (*http.Response, error) {
					calls++
					switch outcome {
					case "invalid-grant":
						return response(400, `{"error":"invalid_grant"}`), nil
					case "invalid-json":
						return response(200, "synthetic-endpoint-secret"), nil
					case "save-failure":
						if err := os.Chmod(path, 0644); err != nil {
							t.Fatal(err)
						}
					}
					return response(200, `{"access_token":"synthetic-rotated-access","refresh_token":"synthetic-rotated-refresh","scope":"openid","id_token":"synthetic-rotated-id"}`), nil
				})
				got, err := entry.run(t.Context(), do, path)
				wantCalls := 1
				var wantErr string
				switch outcome {
				case "missing-refresh":
					wantCalls = 0
					wantErr = "no refresh token; " + advice
					if entry.name == "GetValidTokens" {
						wantErr = "chatgpt token expired and " + wantErr
					}
				case "legacy":
					wantCalls = 0
					wantErr = "chatgpt login predates Sign in with ChatGPT (missing issued client_id); " + advice
				case "invalid-grant":
					wantErr = "chatgpt token refresh rejected (invalid_grant); " + advice + `: token endpoint returned 400 Bad Request: {"error":"invalid_grant"}`
					var grant *ErrInvalidGrant
					if !errors.As(err, &grant) {
						t.Errorf("missing ErrInvalidGrant in %v", err)
					}
				case "invalid-json":
					wantErr = "chatgpt token refresh failed; " + advice + ": token endpoint returned invalid JSON"
				case "save-failure":
					wantErr = fmt.Sprintf("chatgpt oauth file %q must have mode 0600 or 0400 (has 0644)", path)
				case "no-plan-scope":
					disk, loadErr := Load(path)
					if err != nil || loadErr != nil || !reflect.DeepEqual(disk, got) || got.AccessToken != "synthetic-rotated-access" || got.RefreshToken != "synthetic-rotated-refresh" || got.IDToken != "synthetic-rotated-id" || !slices.Equal(got.Scopes, []string{"openid"}) {
						t.Fatalf("returned=%+v stored=%+v err=%v load=%v", got, disk, err, loadErr)
					}
				}
				if calls != wantCalls {
					t.Errorf("calls=%d want=%d", calls, wantCalls)
				}
				if wantErr != "" && (err == nil || err.Error() != wantErr || !reflect.DeepEqual(got, Tokens{}) || !bytes.Equal(before, credentialBytes(t, path))) {
					t.Fatalf("returned=%+v err=%v want=%q (original file must survive)", got, err, wantErr)
				}
			})
		}
	}
}

// Done is first observed when the caller waits for the held per-path mutex.
// This lets the test change the credential after the initial read.
type lockWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (ctx *lockWaitContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func TestRefreshWaitsForPathLock(t *testing.T) {
	for _, entry := range refreshEntryPoints {
		for _, action := range []string{"cancel", "rotate"} {
			t.Run(entry.name+"/"+action, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "oauth.json")
				old := siwcTokens("synthetic-original-access", "synthetic-original-refresh", time.Now().Add(time.Minute))
				writeTokens(t, path, old)
				mu := lockFor(path)
				mu.Lock()
				release := sync.OnceFunc(mu.Unlock)
				defer release()
				parent, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				ctx := &lockWaitContext{Context: parent, waiting: make(chan struct{})}
				done := make(chan struct{})
				var got Tokens
				var err error
				do := stubDoer(func(*http.Request) (*http.Response, error) { return nil, errors.New("unexpected refresh request") })
				go func() { defer close(done); got, err = entry.run(ctx, do, path) }()
				select {
				case <-ctx.waiting:
				case <-parent.Done():
					t.Fatal("caller did not wait for the lock")
				}
				want := old
				if action == "rotate" {
					want = siwcTokens("synthetic-other-access", "synthetic-other-refresh", time.Now().Add(time.Hour))
					writeTokens(t, path, want)
					release()
				} else {
					cancel()
				}
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("caller did not return")
				}
				if action == "rotate" {
					if err != nil || !reflect.DeepEqual(got, want) {
						t.Fatalf("reread=%+v err=%v", got, err)
					}
				} else if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(got, Tokens{}) {
					t.Fatalf("canceled=%+v err=%v", got, err)
				}
				disk, loadErr := Load(path)
				if loadErr != nil || !reflect.DeepEqual(disk, want) {
					t.Fatalf("stored=%+v err=%v", disk, loadErr)
				}
			})
		}
	}
}

func TestAccessTokenWrappers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		run       func(context.Context, Doer, string) (string, error)
		wantCalls int
		want      string
	}{
		{"get", GetValidToken, 0, "synthetic-current"},
		{"force", RefreshAndSave, 1, "synthetic-renewed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "oauth.json")
			calls := 0
			do := stubDoer(func(*http.Request) (*http.Response, error) {
				calls++
				return response(200, `{"access_token":"synthetic-renewed"}`), nil
			})
			if got, err := tc.run(t.Context(), do, path); got != "" || !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("missing file: token=%q err=%v", got, err)
			}
			writeTokens(t, path, siwcTokens("synthetic-current", "synthetic-refresh", time.Now().Add(time.Hour)))
			got, err := tc.run(t.Context(), do, path)
			disk, loadErr := Load(path)
			if err != nil || loadErr != nil || calls != tc.wantCalls || got != tc.want || disk.AccessToken != got {
				t.Fatalf("token=%q calls=%d stored=%q err=%v load=%v", got, calls, disk.AccessToken, err, loadErr)
			}
		})
	}
}
