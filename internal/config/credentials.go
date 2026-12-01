package config

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"syscall"
)

// maxCredentialFileSize bounds credential-file reads. Provider keys and
// Telegram tokens are short bearer tokens; the limit only guards against
// misconfigured paths.
const maxCredentialFileSize = 64 * 1024

// maxAPIKeyFileSize is retained for compatibility with existing callers.
const maxAPIKeyFileSize = maxCredentialFileSize

// APIKey returns the provider credential from api_key_path when configured,
// otherwise from api_key_env. An empty env name yields an empty key so
// providers without credentials (ollama defaults) keep working.
func (p Provider) APIKey() (string, error) {
	if p.APIKeyPath == "" {
		if p.APIKeyEnv == "" {
			return "", nil
		}
		return os.Getenv(p.APIKeyEnv), nil
	}
	return readCredentialFile(p.APIKeyPath, "provider api_key_path")
}

// Token returns the Telegram credential from token_path when configured,
// otherwise from token_env.
func (t Telegram) Token() (string, error) {
	if t.TokenPath == "" {
		if t.TokenEnv == "" {
			return "", nil
		}
		return os.Getenv(t.TokenEnv), nil
	}
	return readCredentialFile(t.TokenPath, "telegram token_path")
}

func checkCredentialFile(stat os.FileInfo, path, label string) error {
	if stat.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s %q must not be a symlink", label, path)
	}
	if !stat.Mode().IsRegular() {
		return fmt.Errorf("%s %q must be a regular file", label, path)
	}
	if perm := stat.Mode().Perm(); perm != 0600 && perm != 0400 {
		return fmt.Errorf("%s %q must have mode 0600 or 0400 (has %04o)", label, path, perm)
	}
	if runtime.GOOS == "linux" {
		native, ok := stat.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("%s %q ownership unknown", label, path)
		}
		if native.Uid != uint32(os.Getuid()) {
			return fmt.Errorf("%s %q must be owned by the current user", label, path)
		}
	}
	if stat.Size() > maxCredentialFileSize {
		return fmt.Errorf("%s %q exceeds %d bytes", label, path, maxCredentialFileSize)
	}
	return nil
}

func checkKeyFile(stat os.FileInfo, path string) error {
	return checkCredentialFile(stat, path, "provider api_key_path")
}

// readCredentialFile loads a bearer token with owner-only permission checks.
// Error messages describe the path and the failed check, never the secret.
func readCredentialFile(path, label string) (string, error) {
	link, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if err := checkCredentialFile(link, path, label); err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	defer f.Close()
	live, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if err := checkCredentialFile(live, path, label); err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxCredentialFileSize+1))
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if len(data) > maxCredentialFileSize {
		return "", fmt.Errorf("%s %q exceeds %d bytes", label, path, maxCredentialFileSize)
	}
	return strings.TrimSpace(string(data)), nil
}

// readAPIKeyFile loads a bearer token with owner-only permission checks.
// Error messages describe the path and the failed check, never the secret.
func readAPIKeyFile(path string) (string, error) {
	return readCredentialFile(path, "provider api_key_path")
}
