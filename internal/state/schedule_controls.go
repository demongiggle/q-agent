package state

import (
	"fmt"
	"time"

	"q-agent/internal/platform"
	"q-agent/internal/redaction"
)

// Omitted fields preserve the original anchor and recurrence.
type SchedulePatch struct {
	Text     *string    `json:"text"`
	At       *time.Time `json:"at"`
	Repeat   *string    `json:"repeat"`
	Timezone *string    `json:"timezone"`
}

func (s *Store) UpdateSchedule(owner platform.Message, id string, patch SchedulePatch, now time.Time) (Schedule, error) {
	if patch == (SchedulePatch{}) {
		return Schedule{}, fmt.Errorf("provide at least one schedule field")
	}
	return s.changeSchedule(owner, id, &patch, false, now)
}

func (s *Store) SetSchedulePaused(owner platform.Message, id string, paused bool, now time.Time) (Schedule, error) {
	return s.changeSchedule(owner, id, nil, paused, now)
}

// Serialize with ScanDue, ClaimRun, FinishRun and deletion. Invalidate old
// attempts in the same commit so resume cannot revive a stale retry.
func (s *Store) changeSchedule(owner platform.Message, id string, patch *SchedulePatch, paused bool, now time.Time) (Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cloneSchedules()
	index := -1
	for i, v := range next.Schedules {
		if v.ID == id && sameOwner(owner, v.Route) {
			index = i
			break
		}
	}
	if index < 0 {
		return Schedule{}, fmt.Errorf("schedule unavailable")
	}
	v := next.Schedules[index]
	if !isLiveSchedule(v) {
		// A one-shot can already be queued or waiting for a retry.
		active := false
		for _, run := range next.Runs {
			if run.ScheduleID == id && runActive(run) {
				active = true
				break
			}
		}
		count := 0
		for _, other := range next.Schedules {
			if other.Route.ConversationKey() == owner.ConversationKey() && isLiveSchedule(other) {
				count++
			}
		}
		if count >= maxSchedules {
			return Schedule{}, fmt.Errorf("too many live schedules")
		}
		if !active {
			return Schedule{}, fmt.Errorf("schedule already finished")
		}
	}
	if patch == nil {
		if v.Paused == paused {
			return v, nil
		}
		v.Paused = paused
	} else {
		if patch.Text != nil {
			v.Text = s.policy.Text(redaction.Persistence, *patch.Text)
		}
		if patch.Repeat != nil {
			v.Repeat = *patch.Repeat
		}
		if patch.Timezone != nil {
			v.Timezone = *patch.Timezone
		}
		if patch.At != nil {
			if !patch.At.After(now) {
				return Schedule{}, fmt.Errorf("at must be in the future")
			}
			v.At = patch.At.UTC()
		}
		if err := validateSchedule(v); err != nil {
			return Schedule{}, err
		}
		old := next.Schedules[index]
		if v.Timezone != old.Timezone && patch.At == nil {
			// Preserve the local clock when only the timezone changes.
			from, _ := time.LoadLocation(old.Timezone)
			to, _ := time.LoadLocation(v.Timezone)
			local := v.At.In(from)
			shifted := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), local.Second(), local.Nanosecond(), to)
			if shifted.Format(time.DateTime) != local.Format(time.DateTime) {
				return Schedule{}, fmt.Errorf("local time does not exist, supply at")
			}
			v.At = shifted.UTC()
		}
		if v.Text == old.Text && v.Repeat == old.Repeat && v.Timezone == old.Timezone && v.At.Equal(old.At) {
			return old, nil
		}
		if v.Kind == "agent" && v.Repeat != "once" && (old.Text != v.Text || old.Repeat == "once") {
			if _, found := findRecentTombstoneLocked(next.Deleted, owner, scheduleTextHash(v.Text), now); found {
				return Schedule{}, fmt.Errorf("cannot restore recently deleted agent work through update")
			}
		}
		for _, other := range next.Schedules {
			if other.ID != id && sameOwner(owner, other.Route) && isLiveSchedule(other) && other.Kind == v.Kind && other.Text == v.Text && other.At.Equal(v.At) && other.Repeat == v.Repeat && other.Timezone == v.Timezone {
				return Schedule{}, fmt.Errorf("duplicate schedule")
			}
		}
	}
	v.NextRunAt = time.Time{}
	if !v.Paused {
		if v.At.After(now) {
			v.NextRunAt = v.At
		} else {
			v.NextRunAt = nextOccurrence(v, now)
		}
		if v.NextRunAt.IsZero() {
			return Schedule{}, fmt.Errorf("no future occurrence, update at before resuming")
		}
	}
	for i := range next.Runs {
		run := &next.Runs[i]
		if run.ScheduleID != id {
			continue
		}
		switch run.Status {
		case "pending":
			run.Status = "cancelled"
			run.RetryAt = time.Time{}
		case "running":
			run.NoRetry = true
		}
	}
	next.Schedules[index] = v
	if err := s.saveSchedules(next); err != nil {
		return Schedule{}, err
	}
	return v, nil
}
