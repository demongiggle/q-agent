package chatgptoauth

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// maxFileSize bounds the OAuth JSON file; tokens are short.
const maxFileSize = 64 * 1024

// ResolvePath expands ~ and returns an absolute path. Empty means default.
func ResolvePath(path string) (string, error) {
	if path == "" {
		path = DefaultPath
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			path = home
		} else {
			path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	return filepath.Abs(path)
}

// ResolveHostPath expands ~ for the host-ID file. Empty means default.
func ResolveHostPath(path string) (string, error) {
	if path == "" {
		path = DefaultHostPath
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			path = home
		} else {
			path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	return filepath.Abs(path)
}

// EnsureHostID loads this host's ext_agent_host_id or creates and persists
// one (urn:uuid:...). The same host must send the same value on every sign-in.
func EnsureHostID(path string) (string, error) {
	full, err := ResolveHostPath(path)
	if err != nil {
		return "", err
	}
	if data, err := os.ReadFile(full); err == nil {
		id := strings.TrimSpace(string(data))
		if validHostID(id) {
			return id, nil
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("host id file: %w", err)
	}
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate host id: %w", err)
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	id := fmt.Sprintf("urn:uuid:%08x-%04x-%04x-%04x-%012x",
		buf[0:4], buf[4:6], buf[6:8], buf[8:10], buf[10:16])
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("create host id directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".chatgpt-host-id-*")
	if err != nil {
		return "", fmt.Errorf("write host id file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.WriteString(id + "\n"); err != nil {
		tmp.Close()
		return "", fmt.Errorf("write host id file: %w", err)
	}
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return "", fmt.Errorf("write host id file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("write host id file: %w", err)
	}
	if err := os.Rename(tmpName, full); err != nil {
		return "", fmt.Errorf("write host id file: %w", err)
	}
	return id, nil
}

func validHostID(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	if strings.ContainsAny(id, " \t\r\n") {
		return false
	}
	return true
}

func checkFile(stat os.FileInfo, path string) error {
	if stat.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("chatgpt oauth file %q must not be a symlink", path)
	}
	if !stat.Mode().IsRegular() {
		return fmt.Errorf("chatgpt oauth file %q must be a regular file", path)
	}
	if perm := stat.Mode().Perm(); perm != 0600 && perm != 0400 {
		return fmt.Errorf("chatgpt oauth file %q must have mode 0600 or 0400 (has %04o)", path, perm)
	}
	if runtime.GOOS == "linux" {
		native, ok := stat.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("chatgpt oauth file %q ownership unknown", path)
		}
		if native.Uid != uint32(os.Getuid()) {
			return fmt.Errorf("chatgpt oauth file %q must be owned by the current user", path)
		}
	}
	if stat.Size() > maxFileSize {
		return fmt.Errorf("chatgpt oauth file %q exceeds %d bytes", path, maxFileSize)
	}
	return nil
}

// legacyTokens reads the pre-SIWQ file shape for migration detection.
type legacyTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresAt    int64  `json:"expires_at"`
	AccountID    string `json:"account_id,omitempty"`
	Email        string `json:"email,omitempty"`
}

// Load reads and validates the stored tokens, accepting the SIWC record and
// the legacy shape (legacy callers keep working until re-login).
func Load(path string) (Tokens, error) {
	full, err := ResolvePath(path)
	if err != nil {
		return Tokens{}, err
	}
	link, err := os.Lstat(full)
	if err != nil {
		return Tokens{}, fmt.Errorf("chatgpt oauth file: %w; run `q-agent login chatgpt`", err)
	}
	if err := checkFile(link, full); err != nil {
		return Tokens{}, err
	}
	f, err := os.Open(full)
	if err != nil {
		return Tokens{}, fmt.Errorf("chatgpt oauth file: %w", err)
	}
	defer f.Close()
	live, err := f.Stat()
	if err != nil {
		return Tokens{}, fmt.Errorf("chatgpt oauth file: %w", err)
	}
	if err := checkFile(live, full); err != nil {
		return Tokens{}, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return Tokens{}, fmt.Errorf("chatgpt oauth file: %w", err)
	}
	var t Tokens
	if err := json.Unmarshal(data, &t); err != nil {
		return Tokens{}, fmt.Errorf("chatgpt oauth file is not valid JSON; run `q-agent login chatgpt` again")
	}
	if t.AccessToken == "" {
		return Tokens{}, fmt.Errorf("chatgpt oauth file has no access token; run `q-agent login chatgpt` again")
	}
	// Backfill derived fields.
	if t.AccountID == "" {
		t.AccountID = t.Subject
	}
	if t.Subject == "" {
		t.Subject = t.AccountID
	}
	if t.ExpiresAt == 0 && t.SavedAt != "" && t.ExpiresIn > 0 {
		if saved, err := time.Parse(time.RFC3339, t.SavedAt); err == nil {
			t.ExpiresAt = saved.Add(time.Duration(t.ExpiresIn) * time.Second).Unix()
		}
	}
	if t.SavedAt == "" && t.ExpiresAt != 0 {
		// Legacy record: keep ExpiresAt as the source of truth.
		var legacy legacyTokens
		_ = json.Unmarshal(data, &legacy)
		_ = legacy
	}
	return t, nil
}

// Save atomically stores tokens with mode 0600.
func Save(path string, t Tokens) error {
	full, err := ResolvePath(path)
	if err != nil {
		return err
	}
	if link, err := os.Lstat(full); err == nil {
		if err := checkFile(link, full); err != nil {
			// Existing path violates strict rules (for example a symlink or
			// loose mode): refuse to follow/replace it blindly.
			return err
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("chatgpt oauth file: %w", err)
	}
	// Keep legacy mirrors in sync so existing readers/caches keep working.
	if t.AccountID == "" {
		t.AccountID = t.Subject
	}
	if t.Subject == "" {
		t.Subject = t.AccountID
	}
	if t.SavedAt != "" && t.ExpiresIn > 0 {
		if saved, err := time.Parse(time.RFC3339, t.SavedAt); err == nil {
			t.ExpiresAt = saved.Add(time.Duration(t.ExpiresIn) * time.Second).Unix()
		}
	}
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create oauth directory: %w", err)
	}
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".chatgpt-oauth-*")
	if err != nil {
		return fmt.Errorf("write oauth file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("write oauth file: %w", err)
	}
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return fmt.Errorf("write oauth file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write oauth file: %w", err)
	}
	if err := os.Rename(tmpName, full); err != nil {
		return fmt.Errorf("write oauth file: %w", err)
	}
	redactTokens(t)
	return nil
}

// ClearTokens removes the stored credential file (sign-out). The host ID is
// retained for the next sign-in. Missing files are not an error.
func ClearTokens(path string) error {
	full, err := ResolvePath(path)
	if err != nil {
		return err
	}
	if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove oauth file: %w", err)
	}
	_ = os.Remove(full + ".lock")
	return nil
}
