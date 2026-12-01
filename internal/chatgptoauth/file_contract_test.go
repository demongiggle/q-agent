package chatgptoauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"q-agent/internal/redaction"
)

func TestSavedCredentialFormatAndLogout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "account", "oauth.json")
	hostPath := filepath.Join(dir, "host-id")
	host, err := EnsureHostID(hostPath)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := redaction.New(redaction.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tok := Tokens{AccessToken: "SYNTHETIC_ACCESS_113", RefreshToken: "SYNTHETIC_REFRESH_113", IDToken: "SYNTHETIC_ID_113", Subject: "subject", ClientID: "oaiapp_saved", SavedAt: "2026-01-01T00:00:00Z", ExpiresIn: 3600}
	if err := Save(path, tok); err != nil {
		t.Fatal(err)
	}
	data := credentialBytes(t, path)
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"access_token": tok.AccessToken, "refresh_token": tok.RefreshToken, "id_token": tok.IDToken, "subject": tok.Subject, "account_id": tok.Subject, "client_id": tok.ClientID, "saved_at": tok.SavedAt, "expires_in": float64(3600), "expires_at": float64(1767229200)}
	if !reflect.DeepEqual(fields, want) || data[len(data)-1] != '\n' {
		t.Fatalf("saved credential=%s", data)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("stat=%v err=%v", info, err)
	}
	for _, s := range []string{tok.AccessToken, tok.RefreshToken, tok.IDToken} {
		if got := policy.Text(redaction.Terminal, s); got != redaction.Marker {
			t.Errorf("terminal redaction=%q", got)
		}
	}
	if err := os.Chmod(path, 0400); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || got.AccessToken != tok.AccessToken || got.AccountID != tok.Subject || got.ExpiresAt != 1767229200 {
		t.Fatalf("loaded=%+v err=%v", got, err)
	}
	if err := os.WriteFile(path+".lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ClearTokens(path); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{path, path + ".lock"} {
		if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stat %s: %v", name, err)
		}
	}
	if got := strings.TrimSpace(string(credentialBytes(t, hostPath))); got != host {
		t.Fatalf("host changed to %q", got)
	}
}

func TestCredentialFileRejections(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		unsafe       bool
	}{
		{"directory", "must be a regular file", true}, {"symlink", "must not be a symlink", true}, {"permissions", "must have mode 0600 or 0400 (has 0644)", true}, {"oversize", "exceeds 65536 bytes", true}, {"json", "is not valid JSON", false}, {"missing-access", "has no access token", false}, {"missing", "run `q-agent login chatgpt`", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "oauth.json")
			var err error
			switch tc.name {
			case "directory":
				err = os.Mkdir(path, 0700)
			case "symlink":
				err = os.Symlink(filepath.Join(dir, "missing-target"), path)
			case "permissions":
				writeTokens(t, path, Tokens{AccessToken: "synthetic-file-marker"})
				err = os.Chmod(path, 0644)
			case "oversize":
				err = os.WriteFile(path, make([]byte, maxFileSize+1), 0600)
			case "json":
				err = os.WriteFile(path, []byte("synthetic-file-marker"), 0600)
			case "missing-access":
				err = os.WriteFile(path, []byte(`{"refresh_token":"synthetic-file-marker"}`), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			_, err = Load(path)
			if err == nil || !strings.Contains(err.Error(), tc.reason) || strings.Contains(err.Error(), "synthetic-file-marker") {
				t.Fatalf("Load=%v", err)
			}
			if tc.unsafe {
				if err := Save(path, Tokens{AccessToken: "replacement"}); err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("Save=%v", err)
				}
			}
		})
	}
}

type ownerFileInfo struct {
	os.FileInfo
	native any
}

func (f ownerFileInfo) Sys() any { return f.native }

func TestCredentialFileOwnership(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ownership check applies on Linux")
	}
	path := filepath.Join(t.TempDir(), "oauth.json")
	writeTokens(t, path, Tokens{AccessToken: "synthetic-access"})
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		native any
		reason string
	}{
		{nil, "ownership unknown"}, {&syscall.Stat_t{Uid: uint32(os.Getuid()) + 1}, "must be owned by the current user"},
	} {
		err := checkFile(ownerFileInfo{stat, tc.native}, path)
		if err == nil || err.Error() != fmt.Sprintf("chatgpt oauth file %q %s", path, tc.reason) {
			t.Fatalf("owner check=%v", err)
		}
	}
}

func TestLegacyExpiryAndIdentityMirrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.json")
	if err := os.WriteFile(path, []byte(`{"access_token":"synthetic-access","account_id":"legacy-account","expires_at":1770000000}`), 0400); err != nil {
		t.Fatal(err)
	}
	tok, err := Load(path)
	if err != nil || tok.Subject != "legacy-account" || tok.Identity() != "legacy-account" || !tok.IsLegacy() || !tok.Expiry().Equal(time.Unix(1770000000, 0)) {
		t.Fatalf("legacy=%+v err=%v", tok, err)
	}
	now := time.Unix(1770000000, 0)
	tok.RefreshToken = "synthetic-refresh"
	if tok.NeedsRefresh(now.Add(-refreshMargin-time.Nanosecond)) || !tok.NeedsRefresh(now.Add(-refreshMargin)) || tok.Expired(now.Add(-time.Nanosecond)) || !tok.Expired(now) {
		t.Fatal("unexpected refresh/expiry boundary")
	}
}
