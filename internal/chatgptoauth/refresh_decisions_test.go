package chatgptoauth

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
