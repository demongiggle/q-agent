package chatgptoauth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"
)

// Per-path refresh serialization: the default max_concurrent=2 lets two chats
// share one OAuth file. Without it both Load the same near-expiry tokens and
// send the same rotating refresh, and a single-use server rejects the second
// with invalid_grant. Atomic rename only protects file completeness, not the
// read/refresh/store transaction, so hold a process-wide lock per resolved
// path plus a best-effort cross-process file lock during the transaction.
var (
	refreshMu    sync.Mutex
	refreshLocks = map[string]*sync.Mutex{}
)

func lockFor(resolved string) *sync.Mutex {
	refreshMu.Lock()
	defer refreshMu.Unlock()
	if mu, ok := refreshLocks[resolved]; ok {
		return mu
	}
	mu := &sync.Mutex{}
	refreshLocks[resolved] = mu
	return mu
}

// lockMutexContext acquires mu or returns ctx.Err(). Polling with TryLock keeps
// startup/task deadlines and cancellation working while another goroutine
// holds the per-path lock.
func lockMutexContext(ctx context.Context, mu *sync.Mutex) error {
	if mu.TryLock() {
		return nil
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if mu.TryLock() {
				return nil
			}
		}
	}
}

// withRefreshFileLock holds an exclusive advisory lock on path+".lock" while
// fn runs. It is best-effort across processes; intra-process safety comes
// from lockFor. Non-Linux platforms skip the syscall.
func withRefreshFileLock(resolved string, fn func() error) error {
	return withRefreshFileLockContext(context.Background(), resolved, fn)
}

// withRefreshFileLockContext is the cancellable variant. It uses a
// non-blocking flock with retry so a stale holder cannot wedge startup
// (EnsureValid 30s), /models (15s), or task cancellation forever. The fast
// path in GetValidTokens avoids taking this lock at all when the stored
// token is still fresh.
func withRefreshFileLockContext(ctx context.Context, resolved string, fn func() error) error {
	if runtime.GOOS != "linux" {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fn()
	}
	dir := filepath.Dir(resolved)
	if err := os.MkdirAll(dir, 0700); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fn()
	}
	f, err := os.OpenFile(resolved+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fn()
	}
	defer f.Close()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			if err := ctx.Err(); err != nil {
				return err
			}
			return fn()
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			// Unexpected flock failure: best-effort fallback without the
			// cross-process lock, but still honor cancellation.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fn()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
