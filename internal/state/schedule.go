package state

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"time"

	"q-agent/internal/platform"
	"q-agent/internal/redaction"
)

const ScheduleGrace = 5 * time.Minute
const maxSchedules = 100
const maxQueuedRuns = 1000
const retainedRuns = 1000

// ScheduleLedgerVersion marks schedules.json files migrated for issue #64.
// Version 0 is the legacy file (no version field). Version 1 adds the
// additive Deleted tombstones used for the live ledger anti-resurrection
// block. New fields stay omitempty so downgraded binaries ignore them
// instead of deleting schedules.
const ScheduleLedgerVersion = 1

// recentDeleteWindow is how long a deleted schedule stays in the live-ledger
// "recently deleted" block so the model does not recreate it from past
// discussion or long-term memory without an explicit user request.
const recentDeleteWindow = 24 * time.Hour

// tombstoneRetention bounds schedules.json growth: tombstones older than
// this are pruned on save. The 24h anti-resurrection window is a subset.
const tombstoneRetention = 7 * 24 * time.Hour

type Schedule struct {
	Paused    bool             `json:"paused,omitempty"`
	ID        string           `json:"id"`
	Route     platform.Message `json:"route"`
	Kind      string           `json:"kind"` // reminder or agent
	Text      string           `json:"text"`
	At        time.Time        `json:"at"`
	Repeat    string           `json:"repeat"` // once, daily, weekly, monthly, yearly
	Timezone  string           `json:"timezone"`
	NextRunAt time.Time        `json:"next_run_at"`
	Missed    int              `json:"missed"`
}

type ScheduledRun struct {
	NoRetry     bool              `json:"no_retry,omitempty"`
	ID          string            `json:"id"`
	ScheduleID  string            `json:"schedule_id"`
	Route       platform.Message  `json:"route"`
	Kind        string            `json:"kind"`
	Text        string            `json:"text"`
	ScheduledAt time.Time         `json:"scheduled_at"`
	Status      string            `json:"status"`
	Parts       []string          `json:"parts,omitempty"`
	Photos      []PhotoAttachment `json:"photos,omitempty"`
	Next        int               `json:"next"`
	// Attempts counts failed executions so far (0 = first try not yet failed).
	// RetryAt gates a pending retry: dispatch must wait until now >= RetryAt.
	Attempts int       `json:"attempts,omitempty"`
	RetryAt  time.Time `json:"retry_at,omitempty"`
}

// Total counts deliverable items: photos first, then text parts.
func (r ScheduledRun) Total() int { return len(r.Photos) + len(r.Parts) }

type scheduleState struct {
	Version   int               `json:"version,omitempty"`
	Schedules []Schedule        `json:"schedules"`
	Runs      []ScheduledRun    `json:"runs"`
	Deleted   []DeletedSchedule `json:"deleted,omitempty"`
}

// DeletedSchedule is a tombstone for issue #64 anti-resurrection. It records
// enough to warn the model ("recently deleted, do not recreate without an
// explicit request") and to scrub matching long-term notes. Route scopes the
// tombstone to the owning chat/user so cross-chat deletes never interfere.
type DeletedSchedule struct {
	Route       platform.Message `json:"route"`
	TextHash    string           `json:"text_hash"`
	TextPreview string           `json:"text_preview,omitempty"`
	DeletedAt   time.Time        `json:"deleted_at"`
	Repeat      string           `json:"repeat,omitempty"`
	Kind        string           `json:"kind,omitempty"`
}

// Copy before mutation: failed writes must not advance in-memory state.
func (s *Store) cloneSchedules() scheduleState {
	return scheduleState{
		Version:   s.schedules.Version,
		Schedules: append([]Schedule(nil), s.schedules.Schedules...),
		Runs:      append([]ScheduledRun(nil), s.schedules.Runs...),
		Deleted:   append([]DeletedSchedule(nil), s.schedules.Deleted...),
	}
}

func (r ScheduledRun) fullyDelivered() bool {
	return !runActive(r) && r.Next == r.Total()
}

func (s *Store) saveSchedules(next scheduleState) error {
	// Keep bounded terminal history, but never discard work or undelivered output.
	terminals := 0
	for _, r := range next.Runs {
		if r.fullyDelivered() {
			terminals++
		}
	}
	if terminals > retainedRuns {
		kept := make([]ScheduledRun, 0, len(next.Runs))
		for _, r := range next.Runs {
			if terminals > retainedRuns && r.fullyDelivered() {
				terminals--
				continue
			}
			kept = append(kept, r)
		}
		next.Runs = kept
	}
	// Bound tombstones so schedules.json stays small. The 24h
	// anti-resurrection window is a subset of this retention.
	if len(next.Deleted) > 0 {
		cutoff := time.Now().Add(-tombstoneRetention)
		kept := next.Deleted[:0]
		for _, d := range next.Deleted {
			if d.DeletedAt.IsZero() || d.DeletedAt.After(cutoff) {
				kept = append(kept, d)
			}
		}
		// Clear tail so pruned tombstones do not linger via backing array.
		for i := len(kept); i < len(next.Deleted); i++ {
			next.Deleted[i] = DeletedSchedule{}
		}
		next.Deleted = kept
	}
	if next.Version == 0 {
		next.Version = ScheduleLedgerVersion
	}
	if err := Atomic(filepath.Join(s.dir, "schedules.json"), next); err != nil {
		return err
	}
	s.schedules = next
	return nil
}
func (s *Store) CreateSchedule(v Schedule, now time.Time) (Schedule, error) {
	return s.createScheduleLocked(v, now, false)
}

// CreateScheduleConfirmed recreates a recently deleted exact-text schedule
// after the user explicitly asks in the current message. The 24h tombstone
// is consumed atomically with the create, so a failed create (past at, bad
// timezone, live cap) does not burn the guard.
func (s *Store) CreateScheduleConfirmed(v Schedule, now time.Time) (Schedule, error) {
	return s.createScheduleLocked(v, now, true)
}

func (s *Store) createScheduleLocked(v Schedule, now time.Time, confirmed bool) (Schedule, error) {
	if v.Repeat == "" {
		v.Repeat = "once"
	}
	if err := validateSchedule(v); err != nil {
		return Schedule{}, err
	}
	if !v.At.After(now) {
		return Schedule{}, fmt.Errorf("at must be in the future")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cloneSchedules()
	// Harness-owned anti-resurrection guard for recurring agent tasks only
	// (reminder/once recreation is routine): an exact-text tombstone younger
	// than 24h in this chat blocks silent re-creation from past discussion
	// or memory. With confirmed=true the matching tombstones are consumed
	// in the same atomic save as the new schedule.
	if v.Kind == "agent" && v.Repeat != "once" {
		wantHash := scheduleTextHash(s.policy.Text(redaction.Persistence, v.Text))
		if d, ok := findRecentTombstoneLocked(next.Deleted, v.Route, wantHash, now); ok {
			if !confirmed {
				return Schedule{}, fmt.Errorf("similar schedule was recently deleted (%s, deleted %s); confirm explicitly to recreate", sanitizeScheduleLine(d.TextPreview), d.DeletedAt.UTC().Format(time.RFC3339))
			}
			kept := make([]DeletedSchedule, 0, len(next.Deleted))
			for _, t := range next.Deleted {
				if t.TextHash == wantHash && t.Kind == "agent" && t.Repeat != "once" && sameChatUser(t.Route, v.Route) && now.Sub(t.DeletedAt) <= recentDeleteWindow {
					continue
				}
				kept = append(kept, t)
			}
			next.Deleted = kept
		}
	}
	count := 0
	for _, old := range next.Schedules {
		if sameOwner(old.Route, v.Route) && old.Kind == v.Kind && old.Text == s.policy.Text(redaction.Persistence, v.Text) && old.At.Equal(v.At) && old.Repeat == v.Repeat && old.Timezone == v.Timezone {
			return old, nil
		}
		// Cap counts live schedules only so fired one-shots do not block the
		// topic forever (done one-shots have NextRunAt zero).
		if old.Route.ConversationKey() == v.Route.ConversationKey() && isLiveSchedule(old) {
			count++
		}
	}
	if count >= maxSchedules {
		return Schedule{}, fmt.Errorf("at most %d schedules per conversation", maxSchedules)
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return Schedule{}, err
	}
	v.ID = hex.EncodeToString(random)
	v.Text = s.policy.Text(redaction.Persistence, v.Text)
	v.At = v.At.UTC()
	v.Paused = false
	v.NextRunAt = v.At
	v.Missed = 0
	v.Route.Text = ""
	v.Route.UpdateID = 0
	v.Route.MessageID = 0
	next.Schedules = append(next.Schedules, v)
	if err := s.saveSchedules(next); err != nil {
		return Schedule{}, err
	}
	return v, nil
}

// CollapseNonForumSchedules normalizes any legacy schedules, runs, and
// tombstones stored with a non-zero TopicID for a group whose Forum Topics are
// currently disabled (chat.is_forum == false) back to TopicID 0. This recovers
// schedules stranded by non-forum message_thread_id values or by disabling
// Topics after a schedule was created. It is a zero-I/O no-op when no entries
// have TopicID != 0 for the chat.
func (s *Store) CollapseNonForumSchedules(platformName string, chatID int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	matches := func(r platform.Message) bool {
		return r.Platform == platformName && r.ChatID == chatID && r.TopicID != 0
	}
	needsSave := false
	for _, v := range s.schedules.Schedules {
		if matches(v.Route) {
			needsSave = true
			break
		}
	}
	if !needsSave {
		for _, v := range s.schedules.Runs {
			if matches(v.Route) {
				needsSave = true
				break
			}
		}
	}
	if !needsSave {
		for _, v := range s.schedules.Deleted {
			if matches(v.Route) {
				needsSave = true
				break
			}
		}
	}
	if !needsSave {
		return 0, nil
	}
	next := s.cloneSchedules()
	collapsed := 0
	for i := range next.Schedules {
		if matches(next.Schedules[i].Route) {
			next.Schedules[i].Route.TopicID = 0
			collapsed++
		}
	}
	for i := range next.Runs {
		if matches(next.Runs[i].Route) {
			next.Runs[i].Route.TopicID = 0
		}
	}
	for i := range next.Deleted {
		if matches(next.Deleted[i].Route) {
			next.Deleted[i].Route.TopicID = 0
		}
	}
	if err := s.saveSchedules(next); err != nil {
		return 0, err
	}
	return collapsed, nil
}
