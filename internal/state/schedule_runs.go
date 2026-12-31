package state

import (
	"fmt"
	"sort"
	"time"

	"q-agent/internal/redaction"
)

// Retry policy for scheduled agent tasks: at most 3 retries after the
// initial failure, each with a longer delay than the last.
const MaxScheduleRetries = 3

// ScheduleRetryDelays controls backoff: index 0 is the delay before retry 1.
var ScheduleRetryDelays = []time.Duration{5 * time.Minute, 15 * time.Minute, 45 * time.Minute}

func scheduleRetryDelay(retry int) time.Duration {
	if retry >= 1 && retry <= len(ScheduleRetryDelays) {
		return ScheduleRetryDelays[retry-1]
	}
	if len(ScheduleRetryDelays) > 0 {
		return ScheduleRetryDelays[len(ScheduleRetryDelays)-1]
	}
	return 45 * time.Minute
}

func runActive(r ScheduledRun) bool { return r.Status == "pending" || r.Status == "running" }

// ScanDue atomically advances schedules AND creates their occurrences. It
// coalesces missed recurrences to the most recent one within the grace window.
// Each schedule may have at most one pending/running occurrence.
func (s *Store) ScanDue(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cloneSchedules()
	changed := false
	active := map[string]bool{}
	queued := 0
	for _, r := range next.Runs {
		if runActive(r) {
			active[r.ScheduleID] = true
		}
		if runActive(r) || r.Next < r.Total() {
			queued++
		}
	}
	for i := range next.Schedules {
		v := &next.Schedules[i]
		if v.Paused || v.NextRunAt.IsZero() || v.NextRunAt.After(now) {
			continue
		}
		if queued >= maxQueuedRuns {
			continue
		} // Backpressure: don't advance work not admitted.
		due := v.NextRunAt
		if v.Repeat != "once" {
			// Look back at most one recurrence, independent of downtime duration.
			// Monthly covers the longest month (31d), yearly the longest year (366d).
			days := 1
			if v.Repeat == "weekly" {
				days = 7
			} else if v.Repeat == "monthly" {
				days = 31
			} else if v.Repeat == "yearly" {
				days = 366
			}
			recent := nextOccurrence(*v, now.AddDate(0, 0, -days-1))
			for !recent.IsZero() && !recent.After(now) {
				if recent.After(due) {
					due = recent
				}
				recent = nextOccurrence(*v, recent)
			}
		}
		v.NextRunAt = nextOccurrence(*v, now)
		changed = true
		id := "schedule:" + v.ID + ":" + due.UTC().Format(time.RFC3339Nano)
		exists := false
		for _, r := range next.Runs {
			if r.ID == id {
				exists = true
				break
			}
		}
		if exists {
			continue
		}
		status := "pending"
		if now.Sub(due) > ScheduleGrace || active[v.ID] {
			status = "missed"
			v.Missed++
		}
		next.Runs = append(next.Runs, ScheduledRun{ID: id, ScheduleID: v.ID, Route: v.Route, Kind: v.Kind, Text: v.Text, ScheduledAt: due, Status: status})
		if status == "pending" {
			active[v.ID] = true
			queued++
		}
	}
	if !changed {
		return nil
	}
	return s.saveSchedules(next)
}

func (s *Store) PendingRuns() []ScheduledRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ScheduledRun
	for _, r := range s.schedules.Runs {
		if r.Status == "pending" {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ScheduledAt.Before(out[j].ScheduledAt) })
	return out
}

// ForceRetryReady clears a pending retry's gate so tests can simulate time
// passing without sleeping through backoff delays.
func (s *Store) ForceRetryReady(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cloneSchedules()
	for i := range next.Runs {
		if next.Runs[i].ID == id && next.Runs[i].Status == "pending" {
			next.Runs[i].RetryAt = time.Time{}
			return s.saveSchedules(next)
		}
	}
	return fmt.Errorf("run not found")
}
func (s *Store) ClaimRun(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cloneSchedules()
	now := time.Now()
	for i := range next.Runs {
		if next.Runs[i].ID == id && next.Runs[i].Status == "pending" {
			if !next.Runs[i].RetryAt.IsZero() && now.Before(next.Runs[i].RetryAt) {
				return false, nil
			}
			// Stop is deterministic: a run whose parent schedule was deleted
			// must not be claimed. Cancel it so retries and restarts end.
			if next.Runs[i].NoRetry || !scheduleExistsLocked(next.Schedules, next.Runs[i].ScheduleID) {
				next.Runs[i].Status = "cancelled"
				next.Runs[i].RetryAt = time.Time{}
				if err := s.saveSchedules(next); err != nil {
					return false, err
				}
				return false, nil
			}
			next.Runs[i].Status = "running"
			next.Runs[i].RetryAt = time.Time{}
			if err := s.saveSchedules(next); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	return false, nil
}

// FinishRun is also the scheduled outbox commit. Delivery progress lives in
// this same record, so a delivered reply cannot cause a run to be replayed.
// Failed/interrupted agent runs are retried up to MaxScheduleRetries times
// with increasing delays; intermediate failures stay pending with no
// deliverable output and only the final failure is committed.
func (s *Store) FinishRun(id, status string, parts []string) error {
	return s.FinishRunWithPhotos(id, status, parts, nil)
}

func (s *Store) FinishRunWithPhotos(id, status string, parts []string, photos []PhotoAttachment) error {
	if status != "succeeded" && status != "failed" && status != "interrupted" && status != "cancelled" {
		return fmt.Errorf("invalid terminal status")
	}
	if len(photos) > 10 {
		return fmt.Errorf("at most 10 photos per reply")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cloneSchedules()
	for i := range next.Runs {
		if next.Runs[i].ID == id {
			if !runActive(next.Runs[i]) {
				return nil
			}
			// Retry failed/interrupted agent work with backoff. Cancelled,
			// succeeded, and reminder runs commit immediately.
			if (status == "failed" || status == "interrupted") && next.Runs[i].Kind == "agent" && next.Runs[i].Attempts < MaxScheduleRetries {
				// Deleted schedules never retry: mark cancelled instead of
				// re-queueing with backoff.
				if next.Runs[i].NoRetry || !scheduleExistsLocked(next.Schedules, next.Runs[i].ScheduleID) {
					next.Runs[i].Status = "cancelled"
					next.Runs[i].RetryAt = time.Time{}
					next.Runs[i].Parts = nil
					next.Runs[i].Photos = nil
					next.Runs[i].Next = 0
					return s.saveSchedules(next)
				}
				next.Runs[i].Attempts++
				next.Runs[i].Status = "pending"
				next.Runs[i].RetryAt = time.Now().Add(scheduleRetryDelay(next.Runs[i].Attempts))
				next.Runs[i].Parts = nil
				next.Runs[i].Photos = nil
				next.Runs[i].Next = 0
				return s.saveSchedules(next)
			}
			next.Runs[i].Status = status
			next.Runs[i].RetryAt = time.Time{}
			next.Runs[i].Parts = append([]string(nil), parts...)
			for j := range next.Runs[i].Parts {
				next.Runs[i].Parts[j] = s.policy.Text(redaction.Remote, next.Runs[i].Parts[j])
			}
			next.Runs[i].Photos = append([]PhotoAttachment(nil), photos...)
			for j := range next.Runs[i].Photos {
				next.Runs[i].Photos[j].Caption = s.policy.Text(redaction.Remote, next.Runs[i].Photos[j].Caption)
				next.Runs[i].Photos[j].Fallback = s.policy.Text(redaction.Remote, next.Runs[i].Photos[j].Fallback)
			}
			return s.saveSchedules(next)
		}
	}
	return fmt.Errorf("run not found")
}

// RecoverRuns is called once before workers and delivery start. Reminder
// output can safely be reconstructed; agent work interrupted by a restart is
// retried with the same backoff as other failures until MaxScheduleRetries.
// Runs whose parent schedule was deleted are cancelled instead of retried.
func (s *Store) RecoverRuns() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cloneSchedules()
	changed := false
	for i := range next.Runs {
		r := &next.Runs[i]
		if r.Status == "running" {
			changed = true
			if r.NoRetry || !scheduleExistsLocked(next.Schedules, r.ScheduleID) {
				r.Status = "cancelled"
				r.RetryAt = time.Time{}
				r.Parts = nil
				r.Photos = nil
				r.Next = 0
				continue
			}
			if r.Kind == "reminder" {
				r.Status = "pending"
			} else if r.Attempts < MaxScheduleRetries {
				r.Attempts++
				r.Status = "pending"
				r.RetryAt = time.Now().Add(scheduleRetryDelay(r.Attempts))
				r.Parts = nil
				r.Photos = nil
				r.Next = 0
			} else {
				r.Status = "interrupted"
				r.RetryAt = time.Time{}
				r.Parts = []string{"Scheduled task interrupted by restart; retries exhausted: " + r.ScheduleID}
			}
		}
	}
	if !changed {
		return nil
	}
	return s.saveSchedules(next)
}

func (s *Store) pendingScheduleReply() (Reply, bool) {
	for _, r := range s.schedules.Runs {
		if r.Next < r.Total() {
			return Reply{ID: r.ID, Route: r.Route, Parts: append([]string(nil), r.Parts...), Photos: append([]PhotoAttachment(nil), r.Photos...), Next: r.Next}, true
		}
	}
	return Reply{}, false
}
func (s *Store) deliveredScheduleReply(id string) error {
	next := s.cloneSchedules()
	for i := range next.Runs {
		if next.Runs[i].ID == id && next.Runs[i].Next < next.Runs[i].Total() {
			next.Runs[i].Next++
			return s.saveSchedules(next)
		}
	}
	return fmt.Errorf("scheduled outbox changed")
}
func (s *Store) deferScheduleReply(id string) error {
	next := s.cloneSchedules()
	for i, r := range next.Runs {
		if r.ID == id {
			next.Runs = append(append(next.Runs[:i:i], next.Runs[i+1:]...), r)
			return s.saveSchedules(next)
		}
	}
	return fmt.Errorf("scheduled outbox changed")
}
