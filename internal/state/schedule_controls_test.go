package state

import (
	"strings"
	"testing"
	"time"
)

func TestSchedulePauseResumeRestart(t *testing.T) {
	for _, phase := range []string{"pending", "retry", "running", "interrupted", "succeeded"} {
		t.Run(phase, func(t *testing.T) {
			s, m, at := scheduleFixture(t)
			v := addSchedule(t, s, m, at, "agent", "daily")
			check(t, s.ScanDue(at))
			run := s.PendingRuns()[0]
			if phase != "pending" {
				claimed, err := s.ClaimRun(run.ID)
				check(t, err)
				if !claimed {
					t.Fatal("not claimed")
				}
			}
			if phase == "retry" {
				check(t, s.FinishRun(run.ID, "failed", nil))
			}
			for range 2 {
				paused, err := s.SetSchedulePaused(m, v.ID, true, at)
				check(t, err)
				if !paused.Paused || !paused.NextRunAt.IsZero() {
					t.Fatal(paused)
				}
			}
			if !strings.Contains(s.ScheduleLedgerText(m), "paused") {
				t.Fatal("missing paused schedule")
			}
			later := at.AddDate(0, 2, 0)
			check(t, s.ScanDue(later))
			if len(s.PendingRuns()) != 0 {
				t.Fatal("paused run pending")
			}
			restarted, err := Open(s.dir, nil)
			check(t, err)
			s = restarted
			for range 2 {
				resumed, err := s.SetSchedulePaused(m, v.ID, false, later)
				check(t, err)
				if resumed.Paused || !resumed.NextRunAt.Equal(later.AddDate(0, 0, 1)) {
					t.Fatal(resumed)
				}
			}
			switch phase {
			case "running":
				check(t, s.FinishRun(run.ID, "failed", nil))
			case "succeeded":
				check(t, s.FinishRun(run.ID, "succeeded", []string{"completed"}))
			default:
				check(t, s.RecoverRuns())
			}
			check(t, s.ScanDue(later))
			_, runs := s.ListSchedules(m)
			if len(runs) != 1 || runs[0].ID != run.ID || !runs[0].RetryAt.IsZero() {
				t.Fatal(runs)
			}
			if phase == "succeeded" {
				if reply, ok := s.Pending(); !ok || reply.Parts[0] != "completed" {
					t.Fatal("lost output")
				}
			} else if runs[0].Status != "cancelled" {
				t.Fatal(runs)
			}
			check(t, s.ScanDue(later.AddDate(0, 0, 1)))
			if len(s.PendingRuns()) != 1 {
				t.Fatal("missing future occurrence")
			}
		})
	}
}

func TestScheduleControlsOnceAndScope(t *testing.T) {
	s, m, at := scheduleFixture(t)
	v := addSchedule(t, s, m, at, "reminder", "once")
	text := "modified"
	for i := range 3 {
		other := m
		switch i {
		case 0:
			other.ChatID++
		case 1:
			other.UserID++
		case 2:
			other.TopicID++
		}
		if _, err := s.SetSchedulePaused(other, v.ID, true, at); err == nil {
			t.Fatal("cross-owner pause")
		}
		if _, err := s.UpdateSchedule(other, v.ID, SchedulePatch{Text: &text}, at); err == nil {
			t.Fatal("cross-owner edit")
		}
	}
	_, err := s.SetSchedulePaused(m, v.ID, true, at.Add(-time.Minute))
	check(t, err)
	if len(s.LiveSchedules(m)) != 1 {
		t.Fatal("paused one-shot hidden")
	}
	if _, err := s.SetSchedulePaused(m, v.ID, false, at); err == nil {
		t.Fatal("expired one-shot resumed")
	}
	future := at.Add(time.Hour)
	for range 2 {
		updated, err := s.UpdateSchedule(m, v.ID, SchedulePatch{Text: &text, At: &future}, at)
		check(t, err)
		if !updated.Paused || updated.ID != v.ID || updated.Text != text {
			t.Fatal(updated)
		}
	}
	_, err = s.SetSchedulePaused(m, v.ID, false, at)
	check(t, err)
	check(t, s.ScanDue(future))
	runs := s.PendingRuns()
	if len(runs) != 1 || runs[0].Text != text {
		t.Fatal(runs)
	}
	check(t, s.FinishRun(runs[0].ID, "succeeded", nil))
	if _, err = s.SetSchedulePaused(m, v.ID, true, future); err == nil {
		t.Fatal("completed one-shot resurrected")
	}
	check(t, s.DeleteSchedule(m, v.ID))
	if _, err = s.SetSchedulePaused(m, v.ID, false, future); err == nil {
		t.Fatal("deleted schedule resumed")
	}
}

func TestScheduleUpdateDST(t *testing.T) {
	s, m, _ := scheduleFixture(t)
	at := time.Date(2026, 2, 28, 18, 30, 0, 0, time.UTC) // Sunday 02:30 in Taipei
	v := addSchedule(t, s, m, at, "agent", "daily")
	zone, repeat := "America/New_York", "weekly"
	updated, err := s.UpdateSchedule(m, v.ID, SchedulePatch{Timezone: &zone, Repeat: &repeat}, at.Add(-time.Hour))
	check(t, err)
	first := time.Date(2026, 3, 1, 7, 30, 0, 0, time.UTC)
	if !updated.NextRunAt.Equal(first) {
		t.Fatal(updated)
	}
	check(t, s.ScanDue(first))
	_, err = s.SetSchedulePaused(m, v.ID, true, first)
	check(t, err)
	resumed, err := s.SetSchedulePaused(m, v.ID, false, first)
	check(t, err)
	if !resumed.NextRunAt.Equal(time.Date(2026, 3, 15, 6, 30, 0, 0, time.UTC)) {
		t.Fatal(resumed)
	}
	bad := "not/a/timezone"
	if _, err = s.UpdateSchedule(m, v.ID, SchedulePatch{Timezone: &bad}, first); err == nil {
		t.Fatal("bad zone")
	}
	if got := s.LiveSchedules(m)[0]; got.Timezone != zone || got.Repeat != repeat {
		t.Fatal("partial edit")
	}
}
