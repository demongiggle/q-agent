package chatgptoauth

import (
	"context"
	"errors"
	"fmt"
	"time"
)

func requireCurrent(t Tokens) error {
	if t.IsLegacy() {
		return fmt.Errorf("chatgpt login predates Sign in with ChatGPT (missing issued client_id); run `q-agent login chatgpt` again")
	}
	return nil
}

// GetValidTokens returns usable credentials, refreshing and persisting when
// the stored token is near expiry. A lock-free fast path returns fresh tokens
// without taking any lock; only the refresh transaction re-reads the file
// under the cancellable per-path + file locks so concurrent callers share one
// refresh and startup/task deadlines stay effective.
func GetValidTokens(ctx context.Context, do Doer, path string) (Tokens, error) {
	if err := ctx.Err(); err != nil {
		return Tokens{}, err
	}
	// Fast path: no locks, so a stuck sibling cannot block fresh credentials
	// and cannot wedge EnsureValid / Models deadlines.
	t, err := Load(path)
	if err != nil {
		return Tokens{}, err
	}
	if err := requireCurrent(t); err != nil {
		return Tokens{}, err
	}
	if !t.NeedsRefresh(time.Now()) {
		redactTokens(t)
		return t, nil
	}
	return refreshStored(ctx, do, path, func(t Tokens) bool {
		return !t.NeedsRefresh(time.Now())
	}, "chatgpt token expired and no refresh token; run `q-agent login chatgpt` again")
}

// GetValidToken returns a usable access token, refreshing and persisting when
// the stored token is near expiry.
func GetValidToken(ctx context.Context, do Doer, path string) (string, error) {
	t, err := GetValidTokens(ctx, do, path)
	if err != nil {
		return "", err
	}
	return t.AccessToken, nil
}

// RefreshAndSaveWithStale forces a refresh (used for a 401 retry) but first
// re-reads under the cancellable per-path lock: if another goroutine already
// rotated past staleAccess, its fresh token is reused instead of spending the
// new refresh. A lock-free fast path covers that reuse case so 401 retries do
// not block on a stuck holder when the file is already fresh.
func RefreshAndSaveWithStale(ctx context.Context, do Doer, path, staleAccess string) (Tokens, error) {
	if err := ctx.Err(); err != nil {
		return Tokens{}, err
	}
	if staleAccess != "" {
		t, err := Load(path)
		if err == nil && requireCurrent(t) == nil && canReuseAfterRejection(t, staleAccess) {
			redactTokens(t)
			return t, nil
		}
	}
	return refreshStored(ctx, do, path, func(t Tokens) bool {
		return canReuseAfterRejection(t, staleAccess)
	}, "no refresh token; run `q-agent login chatgpt` again")
}

func canReuseAfterRejection(t Tokens, staleAccess string) bool {
	return staleAccess != "" && t.AccessToken != staleAccess && !t.NeedsRefresh(time.Now())
}

// RefreshAndSave forces a refresh regardless of expiry (used for a 401 retry).
func RefreshAndSave(ctx context.Context, do Doer, path string) (string, error) {
	t, err := RefreshAndSaveWithStale(ctx, do, path, "")
	if err != nil {
		return "", err
	}
	return t.AccessToken, nil
}

// EnsureValid is the startup preflight: it loads the file and, when the
// access token is expired or near expiry, refreshes it now instead of letting
// the first user task fail. A missing/unusable file or a failed refresh
// reports `run q-agent login chatgpt` before serve starts.
func EnsureValid(ctx context.Context, do Doer, path string) (Tokens, error) {
	t, err := GetValidTokens(ctx, do, path)
	if err != nil {
		return Tokens{}, err
	}
	if t.AccessToken == "" {
		return Tokens{}, fmt.Errorf("chatgpt oauth file has no access token; run `q-agent login chatgpt` again")
	}
	return t, nil
}

func refreshStored(ctx context.Context, do Doer, path string, reuse func(Tokens) bool, missingRefresh string) (Tokens, error) {
	full, err := ResolvePath(path)
	if err != nil {
		return Tokens{}, err
	}
	mu := lockFor(full)
	if err := lockMutexContext(ctx, mu); err != nil {
		return Tokens{}, err
	}
	defer mu.Unlock()
	var out Tokens
	lockErr := withRefreshFileLockContext(ctx, full, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		t, err := Load(path)
		if err != nil {
			return err
		}
		if err := requireCurrent(t); err != nil {
			return err
		}
		if reuse(t) {
			redactTokens(t)
			out = t
			return nil
		}
		if t.RefreshToken == "" {
			return errors.New(missingRefresh)
		}
		next, err := RefreshWithHost(ctx, do, t.RefreshToken, t.ClientID, t.ExtAgentHostID, t)
		if err != nil {
			if _, ok := err.(*ErrInvalidGrant); ok {
				return fmt.Errorf("chatgpt token refresh rejected (invalid_grant); run `q-agent login chatgpt` again: %w", err)
			}
			return fmt.Errorf("chatgpt token refresh failed; run `q-agent login chatgpt` again: %w", err)
		}
		if err := Save(path, next); err != nil {
			return err
		}
		out = next
		return nil
	})
	if lockErr != nil {
		return Tokens{}, lockErr
	}
	return out, nil
}
