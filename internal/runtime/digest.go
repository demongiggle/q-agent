package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"q-agent/internal/platform"
	"q-agent/internal/redaction"
	"q-agent/internal/state"
	"q-agent/internal/telegram"
)

// Daytime fast-path thresholds (issue #34 Phase 0): a chat with this much
// unconsolidated journal does not wait for the nightly sweep. digestPass
// enrolls it on the next minute tick even when sweep==false.
const smallDigestMinPending = 20
const smallDigestMinBytes = 512 * 1024

// maxDigestAttempts bounds per-chat digest retries. The prompt allows the
// model to return [] when a batch has no durable facts (handled as a
// successful no-op ack), so any remaining "empty digest summary" or provider
// error that reaches the retry loop is either transient or a poison pill.
// Retrying hourly forever (attempt 12+ observed) only spams logs; after a few
// tries we park until the next nightly sweep re-enrolls the chat.
const maxDigestAttempts = 4

type digestRetry struct {
	epoch uint64
	retry state.MemoryRetry
}

func memoryLocation(cfg string) *time.Location {
	if cfg != "" {
		if loc, err := time.LoadLocation(cfg); err == nil {
			return loc
		}
	}
	return time.Local
}

func untilNextDigest(now time.Time, loc *time.Location, hour, min int) time.Duration {
	local := now.In(loc)
	next := time.Date(local.Year(), local.Month(), local.Day(), hour, min, 0, 0, loc)
	if !next.After(local) {
		next = time.Date(local.Year(), local.Month(), local.Day()+1, hour, min, 0, 0, loc)
	}
	// time.Date normalizes month overflow (Day+1) and DST gaps/skips; a
	// skipped wall time may resolve off by an hour. The digest loop's minute
	// tick re-arms pendingSweep when now passes next, so DST only shifts one
	// sweep rather than skipping it.
	return next.Sub(local)
}

func digestRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 7 {
		return time.Hour
	}
	delay := time.Minute * time.Duration(1<<(attempt-1))
	if delay > time.Hour {
		return time.Hour
	}
	return delay
}

// Nightly sweeps enroll pending work; completion wakes only resume
// enrolled work. One worker visits each chat once per round for fair batching.
func (r *Runtime) digestSweep(ctx context.Context) error { return r.digestWork(ctx, true) }

func (r *Runtime) digestWork(ctx context.Context, sweep bool) error {
	// Disabled memory retains notes/pending for /memory, /forget, and a
	// later re-enable; it only stops new journaling (see run) and sweeps.
	if !r.Config.Memory.Enabled {
		return nil
	}
	r.digestMu.Lock()
	defer r.digestMu.Unlock()
	for {
		progress, err := r.digestPass(ctx, sweep)
		if err != nil {
			return err
		}
		if !progress {
			return nil
		}
		sweep = false
	}
}

func (r *Runtime) rememberDigestRetry(key string, epoch uint64, retry state.MemoryRetry) error {
	r.mu.Lock()
	if r.digestRetries == nil {
		r.digestRetries = map[string]digestRetry{}
	}
	r.digestRetries[key] = digestRetry{epoch: epoch, retry: retry}
	r.mu.Unlock()
	err := r.Store.RetryMemory(key, epoch, retry)
	if err != nil && !errors.Is(err, state.ErrStaleDigest) {
		r.report(err)
	}
	return err
}

func (r *Runtime) digestPass(ctx context.Context, sweep bool) (bool, error) {
	chats, err := r.Store.ListChats()
	if err != nil {
		return false, err
	}
	progress := false
	for _, chat := range chats {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		mem, loadErr := r.Store.SnapshotDigest(chat.Key)
		r.mu.Lock()
		local, hasLocal := r.digestRetries[chat.Key]
		_, busy := r.active[chat.Key]
		hasQueued := r.hasQueuedForLocked(chat.Key)
		maintenance := r.Maintenance != nil && r.Maintenance.Busy()
		r.mu.Unlock()
		retry := mem.Retry
		if hasLocal && (loadErr != nil || local.epoch == 0 || local.epoch == mem.Epoch) {
			retry = local.retry
		}
		if loadErr != nil {
			// Keep storage failures scheduled even when their retry state cannot write.
			if hasLocal && time.Now().Before(retry.NextAt) {
				continue
			}
			retry.Work = true
			retry.Attempts++
			if retry.Attempts >= maxDigestAttempts {
				// Park until the next nightly sweep re-enrolls; pending stays.
				r.rememberDigestRetry(chat.Key, local.epoch, state.MemoryRetry{})
				r.mu.Lock()
				delete(r.digestRetries, chat.Key)
				r.mu.Unlock()
				r.report(loadErr)
				r.logf("[MEMORY] Digest giving up after %d attempts | workspace=%s error=%q", retry.Attempts, chat.Key, r.Options.Redaction.Text(redaction.Terminal, loadErr.Error()))
				continue
			}
			retry.NextAt = time.Now().Add(digestRetryDelay(retry.Attempts))
			r.rememberDigestRetry(chat.Key, local.epoch, retry)
			r.report(loadErr)
			continue
		}
		if mem.LegacyBaseline && !mem.MigrationReported {
			r.report(r.Store.ReportMemoryMigration(chat.Key, chat.WorkspaceRoute()))
		}
		if sweep && (len(mem.Pending) > 0 || busy || hasQueued || maintenance) {
			retry.Work = true
		}
		// Daytime fast path: a chat with lots of unconsolidated journal does
		// not wait for the nightly sweep; the minute tick picks it up.
		if !sweep && (len(mem.Pending) >= smallDigestMinPending || mem.PendingBytes() >= smallDigestMinBytes) {
			retry.Work = true
		}
		if len(mem.Pending) == 0 {
			if busy || hasQueued || maintenance {
				if retry.Work {
					retry.Deferred = true
					r.rememberDigestRetry(chat.Key, mem.Epoch, retry)
				}
			} else {
				if retry != (state.MemoryRetry{}) || mem.Retry != (state.MemoryRetry{}) {
					r.rememberDigestRetry(chat.Key, mem.Epoch, state.MemoryRetry{})
				}
				r.mu.Lock()
				delete(r.digestRetries, chat.Key)
				r.mu.Unlock()
			}
			continue
		}
		if !retry.Work || time.Now().Before(retry.NextAt) {
			continue
		}
		if busy || hasQueued || maintenance {
			retry.Deferred = true
			r.rememberDigestRetry(chat.Key, mem.Epoch, retry)
			continue
		}
		if !mem.Retry.Work {
			// Enroll the round durably before model work. If capacity eviction
			// invalidates the result, the remaining sources still need a retry.
			if err := r.rememberDigestRetry(chat.Key, mem.Epoch, retry); err != nil {
				if !errors.Is(err, state.ErrStaleDigest) {
					retry.Attempts++
					if retry.Attempts >= maxDigestAttempts {
						r.rememberDigestRetry(chat.Key, mem.Epoch, state.MemoryRetry{})
						r.mu.Lock()
						delete(r.digestRetries, chat.Key)
						r.mu.Unlock()
						r.report(err)
						r.logf("[MEMORY] Digest giving up after %d attempts | workspace=%s error=%q", retry.Attempts, chat.Key, r.Options.Redaction.Text(redaction.Terminal, err.Error()))
					} else {
						retry.NextAt = time.Now().Add(digestRetryDelay(retry.Attempts))
						r.rememberDigestRetry(chat.Key, mem.Epoch, retry)
					}
				}
				continue
			}
		}
		err := r.digestChat(ctx, chat.Key, chat.Record)
		if err != nil {
			if errors.Is(err, state.ErrStaleDigest) {
				r.mu.Lock()
				delete(r.digestRetries, chat.Key)
				r.mu.Unlock()
				// Another commit/forget/eviction changed the snapshot. Revisit fairly.
				progress = true
				continue
			}
			retry.Work, retry.Deferred = true, false
			retry.Attempts++
			if retry.Attempts >= maxDigestAttempts {
				// Park until the next nightly sweep re-enrolls; pending stays.
				// This bounds hourly retries to maxDigestAttempts per cycle
				// instead of growing to attempt 12+ with hourly 1h backoff.
				r.rememberDigestRetry(chat.Key, mem.Epoch, state.MemoryRetry{})
				r.mu.Lock()
				delete(r.digestRetries, chat.Key)
				r.mu.Unlock()
				r.report(err)
				r.logf("[MEMORY] Digest giving up after %d attempts | workspace=%s error=%q", retry.Attempts, chat.Key, r.Options.Redaction.Text(redaction.Terminal, err.Error()))
				continue
			}
			retry.NextAt = time.Now().Add(digestRetryDelay(retry.Attempts))
			r.rememberDigestRetry(chat.Key, mem.Epoch, retry)
			r.report(err)
			r.logf("[MEMORY] Digest failed; retry scheduled | workspace=%s attempt=%d retry_at=%s error=%q", chat.Key, retry.Attempts, retry.NextAt.Format(time.RFC3339), r.Options.Redaction.Text(redaction.Terminal, err.Error()))
			continue
		}
		r.mu.Lock()
		delete(r.digestRetries, chat.Key)
		r.mu.Unlock()
		progress = true
	}
	return progress, nil
}

func (r *Runtime) digestChat(ctx context.Context, key string, rec state.ChatRecord) error {
	mem, err := r.Store.SnapshotDigest(key)
	if err != nil {
		return err
	}
	transcripts, count := r.digestBatch(mem)
	if count == 0 {
		return nil
	}
	route := platform.Message{Platform: rec.Platform, ChatID: rec.ChatID, UserID: rec.Owner}
	selected, err := r.chatModel(route)
	if err != nil {
		return err
	}
	thinking := ""
	if selected.Thinking != nil {
		thinking = *selected.Thinking
	}
	providerName, model, thinking := r.Config.ResolveModelOverride(
		r.Config.Memory.Override, selected.Provider, selected.Model, thinking)
	provider, err := r.Providers(state.Conversation{Provider: providerName, Model: model})
	if err != nil {
		return err
	}
	defer closeProvider(provider)
	var summaries []string
	for _, transcript := range transcripts {
		summary, err := r.distill(ctx, provider, model, thinking, transcript)
		if err != nil {
			return err
		}
		summary = strings.TrimSpace(r.Store.RedactMemoryText(r.Options.Redaction.Text(redaction.Remote, summary)))
		if summary == "" {
			// Empty model output is a prompt violation (the prompt asks for
			// strict JSON, and [] is the valid "no facts" reply), so keep it
			// retryable - the retry cap in digestPass bounds it. Skipping
			// here would silently drop the batch on a transient glitch.
			// Fragment-level empties are still tolerated below only when at
			// least one fragment produced output; all-empty stays an error.
			// Note: valid [] is handled later as a successful no-op ack.
			if len(transcripts) > 1 {
				continue
			}
			return fmt.Errorf("empty digest summary")
		}
		summaries = append(summaries, summary)
	}
	if len(summaries) == 0 {
		return fmt.Errorf("empty digest summary")
	}
	date := time.Now().In(memoryLocation(r.Config.Memory.Timezone)).Format("2006-01-02")
	var fresh []state.MemoryEntry
	var bulletParts []string
	for _, s := range summaries {
		if notes, ok := parseDistilledJSON(s, date); ok {
			fresh = append(fresh, notes...)
			continue
		}
		if extracted := extractBracketJSON(s); extracted != "" {
			if notes, ok := parseDistilledJSON(extracted, date); ok {
				fresh = append(fresh, notes...)
				continue
			}
		}
		if len(mem.Suppressed) > 0 {
			lines := slices.DeleteFunc(strings.Split(s, "\n"), mem.Suppresses)
			s = strings.TrimSpace(strings.Join(lines, "\n"))
			if s == "" {
				continue
			}
		}
		bulletParts = append(bulletParts, s)
	}
	if len(bulletParts) > 0 {
		// Legacy bullet path stays one entry per digest batch so fragments of
		// a single oversized source commit as one group, as before.
		joined := strings.Join(bulletParts, "\n")
		fresh = append(fresh, state.MemoryEntry{Date: date, Text: joined, Kind: "fact", Keys: state.ExtractMemoryKeys(joined), Importance: 3})
	}
	fresh = slices.DeleteFunc(fresh, func(e state.MemoryEntry) bool { return mem.Suppresses(e.Text) })
	if len(fresh) == 0 {
		// The prompt allows "an array of 0-8 objects": [] validly means the
		// batch had no lasting facts (small talk, one-off output). The
		// provider is alive and normal chat works; retrying the same
		// transcript would return [] again forever. Ack without new notes.
		result := r.Store.PrepareMemory(mem, r.Config.Memory.MaxBytes)
		r.logf("[MEMORY] Digest acknowledged without new notes | workspace=%s count=%d", key, count)
		return r.Store.CommitDigest(key, mem, result, count, route, nil, time.Now(), r.Config.Memory.MaxBytes)
	}
	result := mem
	result.Entries = mergeMemoryEntries(mem.Entries, fresh)
	compacted := false
	if result.Bytes() > r.Config.Memory.MaxBytes {
		var compactErr error
		result, compacted, compactErr = r.compactMemory(ctx, provider, model, thinking, result, date)
		if compactErr != nil {
			r.report(compactErr)
		}
	}
	result = r.Store.PrepareMemory(result, r.Config.Memory.MaxBytes)
	dropped := result.Loss.DroppedNoteBytes > mem.Loss.DroppedNoteBytes
	// Store the full digest; only notify a two-line highlight to keep chat quiet.
	notice := ""
	if len(result.Entries) > 0 {
		notice = result.Entries[len(result.Entries)-1].Text
	}
	notice = digestOneLineNotice(date, notice, compacted, dropped)
	return r.Store.CommitDigest(key, mem, result, count, route, telegram.FormatAndSplit(notice), time.Now(), r.Config.Memory.MaxBytes)
}

// digestOneLineNotice keeps the full digest in storage (/memory) but notifies
// only a two-line highlight, localized to the language the user uses most.
// Line 1 is the digest notice, line 2 is the labeled highlight so users don't
// mistake it for the only note stored that day.
func digestOneLineNotice(date, note string, compacted, dropped bool) string {
	highlight := digestHighlight(note)
	chinese := digestIsChinese(note)
	if highlight == "" {
		if chinese {
			return fmt.Sprintf("%s 記憶已整理，詳見 /memory。", date)
		}
		return fmt.Sprintf("%s memory digested, see /memory for full notes.", date)
	}
	if chinese {
		head := fmt.Sprintf("%s 記憶已整理，詳見 /memory。", date)
		if compacted {
			head += "（舊筆記已壓縮）"
		}
		if dropped {
			head += "（部分筆記已精簡）"
		}
		return head + "\n重點：" + highlight
	}
	head := fmt.Sprintf("%s memory digested, see /memory for full notes.", date)
	if compacted {
		head += " Older notes compacted."
	}
	if dropped {
		head += " Some notes trimmed."
	}
	return head + "\nHighlight: " + highlight
}

// digestHighlight picks today's top highlight: the first bullet of the newest
// stored note, collapsed to one line.
func digestHighlight(note string) string {
	for _, line := range strings.Split(note, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		t = strings.TrimLeft(t, "-*•·> ")
		// Strip ordered-list prefixes like "1. " or "1) ".
		i := 0
		for i < len(t) && t[i] >= '0' && t[i] <= '9' {
			i++
		}
		if i > 0 && i < len(t) && (t[i] == '.' || t[i] == ')') {
			t = strings.TrimSpace(t[i+1:])
		}
		t = strings.Join(strings.Fields(t), " ")
		if t == "" {
			continue
		}
		const maxHighlightRunes = 140
		if r := []rune(t); len(r) > maxHighlightRunes {
			t = string(r[:maxHighlightRunes]) + "…"
		}
		return t
	}
	return ""
}

// digestIsChinese reports whether text is predominantly in the user's Chinese,
// used to pick the notice wrapper language. The highlight itself already
// carries the user's wording via distill.
func digestIsChinese(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// A single digest worker handles nightly, deferred, and retry work. The minute
// tick also recovers from a missed wake or a failed registry/storage read.
// No startup sweep: pending journal waits for the next wall-clock digest;
// boot only resumes already-enrolled retry/deferred work.
func (r *Runtime) digestLoop(ctx context.Context) {
	loc := memoryLocation(r.Config.Memory.Timezone)
	hour, minute, err := parseDigestAtLocal(r.Config.Memory.DigestAt)
	if err != nil {
		r.report(err)
		return
	}
	next := time.Now().Add(untilNextDigest(time.Now(), loc, hour, minute))
	pendingSweep := false
	globalRetry := state.MemoryRetry{}
	for ctx.Err() == nil {
		now := time.Now()
		if !now.Before(next) {
			pendingSweep = true
			next = now.Add(untilNextDigest(now, loc, hour, minute))
		}
		if !now.Before(globalRetry.NextAt) {
			err := r.digestWork(ctx, pendingSweep)
			if err != nil {
				r.report(err)
				globalRetry.Attempts++
				globalRetry.NextAt = time.Now().Add(digestRetryDelay(globalRetry.Attempts))
			} else {
				pendingSweep = false
				globalRetry = state.MemoryRetry{}
			}
			r.mu.Lock()
			r.digestGlobalRetry = globalRetry
			r.mu.Unlock()
		}
		delay := time.Until(next)
		if delay > time.Minute {
			delay = time.Minute
		}
		if d := time.Until(globalRetry.NextAt); !globalRetry.NextAt.IsZero() && d > 0 && d < delay {
			delay = d
		}
		r.mu.Lock()
		for _, retry := range r.digestRetries {
			if d := time.Until(retry.retry.NextAt); !retry.retry.NextAt.IsZero() && d > 0 && d < delay {
				delay = d
			}
		}
		wake := r.digestWake
		r.mu.Unlock()
		if delay < 0 {
			delay = 0
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func parseDigestAtLocal(s string) (int, int, error) {
	var h, m int
	if _, err := fmt.Sscanf(s, "%d:%d", &h, &m); err != nil {
		return 0, 0, fmt.Errorf("invalid memory digest_at %q: want HH:MM", s)
	}
	if h < 0 || h > 23 || m < 0 || m > 59 || len(s) != 5 || s[2] != ':' {
		return 0, 0, fmt.Errorf("invalid memory digest_at %q: want HH:MM", s)
	}
	return h, m, nil
}
