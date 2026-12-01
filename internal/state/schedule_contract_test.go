package state

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestScheduleCalendarScanAcrossRestart(t *testing.T) {
	for _, tc := range []struct{ name, repeat, zone, at, next string }{
		{"short month", "monthly", "Asia/Taipei", "2026-01-31T01:00:00Z", "2026-02-28T01:00:00Z"},
		{"DST gap", "daily", "America/New_York", "2026-03-07T07:30:00Z", "2026-03-09T06:30:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, owner, _ := scheduleFixture(t)
			at, err := time.Parse(time.RFC3339, tc.at)
			check(t, err)
			v, err := s.CreateSchedule(Schedule{Route: owner, Kind: "agent", Text: "calendar", Repeat: tc.repeat, Timezone: tc.zone, At: at}, at.Add(-time.Hour))
			check(t, err)
			check(t, s.ScanDue(at))
			s, err = Open(s.dir, nil)
			check(t, err)
			check(t, s.ScanDue(at))
			list, runs := s.ListSchedules(owner)
			if len(list) != 1 || list[0].NextRunAt.UTC().Format(time.RFC3339) != tc.next || len(runs) != 1 || runs[0].ID != "schedule:"+v.ID+":"+tc.at || runs[0].Status != "pending" {
				t.Fatalf("schedules %+v, runs %+v", list, runs)
			}
		})
	}
}

func TestScheduleDeleteCommitBoundary(t *testing.T) {
	for _, failLedger := range []bool{true, false} {
		t.Run(map[bool]string{true: "ledger write fails", false: "memory read fails"}[failLedger], func(t *testing.T) {
			s, owner, at := scheduleFixture(t)
			other := owner
			other.TopicID++
			target := addSchedule(t, s, owner, at, "agent", "daily")
			sibling := addSchedule(t, s, other, at, "agent", "daily")
			check(t, s.ScanDue(at))
			_, err := s.AppendMemory(owner.WorkspaceKey(), "2026-01-01", target.Text, 8192)
			check(t, err)
			path := s.memoryPath(owner.WorkspaceKey())
			if failLedger {
				path = filepath.Join(s.dir, "schedules.json")
			}
			check(t, os.Rename(path, path+".saved"))
			check(t, os.Mkdir(path, 0700))
			result, err := s.DeleteSchedules(owner, []string{target.ID, sibling.ID, "missing", target.ID})
			if failLedger {
				if err == nil || !reflect.DeepEqual(result, DeleteSchedulesResult{}) {
					t.Fatalf("failed commit: %+v, %v", result, err)
				}
			} else if err != nil || len(result.Deleted) != 1 || result.Deleted[0].ID != target.ID || result.PendingCancelled != 1 || !slices.Equal(result.NotFound, []string{sibling.ID, "missing"}) || result.MemoryNotesRemoved != 0 || result.MemoryPendingRemoved != 0 {
				t.Fatalf("partial delete: %+v, %v", result, err)
			}
			check(t, os.Remove(path))
			check(t, os.Rename(path+".saved", path))
			for _, restart := range []bool{false, true} {
				if restart {
					s, err = Open(s.dir, nil)
					check(t, err)
				}
				targets, runs := s.ListSchedules(owner)
				_, tomb := s.RecentTombstoneMatch(owner, target.Text)
				wantStatus := "cancelled"
				if failLedger {
					wantStatus = "pending"
				}
				wantTargets := 0
				if failLedger {
					wantTargets = 1
				}
				if len(targets) != wantTargets || tomb == failLedger || len(runs) != 1 || runs[0].Status != wantStatus {
					t.Fatalf("restart=%v target=%+v tombstone=%v runs=%+v", restart, targets, tomb, runs)
				}
				others, otherRuns := s.ListSchedules(other)
				if len(others) != 1 || others[0].ID != sibling.ID || len(otherRuns) != 1 || otherRuns[0].Status != "pending" {
					t.Fatalf("sibling %+v %+v", others, otherRuns)
				}
				mem, err := s.LoadMemory(owner.WorkspaceKey())
				check(t, err)
				if len(mem.Entries) != 1 || mem.Entries[0].Text != target.Text {
					t.Fatalf("memory %+v", mem)
				}
			}
		})
	}
}

func TestScheduleDeleteByTextAcrossTopics(t *testing.T) {
	s, owner, at := scheduleFixture(t)
	other := owner
	other.TopicID++
	sibling := addSchedule(t, s, other, at, "agent", "daily")
	one := addSchedule(t, s, owner, at, "agent", "daily")
	two := addSchedule(t, s, owner, at.Add(time.Hour), "agent", "daily")
	result, err := s.DeleteSchedulesMatching(owner, one.Text)
	check(t, err)
	if len(result.Deleted) != 2 || result.Deleted[0].ID != one.ID || result.Deleted[1].ID != two.ID {
		t.Fatalf("delete result %+v", result)
	}
	if _, err = s.DeleteSchedulesMatching(owner, one.Text); err == nil || !strings.Contains(err.Error(), "1 schedule(s) exist in other topic(s)") {
		t.Fatalf("sibling hint %v", err)
	}
	left := s.LiveSchedules(other)
	if len(left) != 1 || left[0].ID != sibling.ID {
		t.Fatalf("sibling %+v", left)
	}
}

func TestScheduleRetryAndMixedDeliveryAcrossRestart(t *testing.T) {
	s, owner, at := scheduleFixture(t)
	v := addSchedule(t, s, owner, at, "agent", "once")
	check(t, s.ScanDue(at))
	id := "schedule:" + v.ID + ":" + at.Format(time.RFC3339Nano)
	claim := func(want bool) {
		t.Helper()
		got, err := s.ClaimRun(id)
		check(t, err)
		if got != want {
			t.Fatalf("claimed %v, want %v", got, want)
		}
	}
	claim(true)
	claim(false)
	check(t, s.FinishRun(id, "failed", []string{"retry detail"}))
	s, err := Open(s.dir, nil)
	check(t, err)
	pending := s.PendingRuns()
	if len(pending) != 1 || pending[0].Attempts != 1 || pending[0].RetryAt.IsZero() {
		t.Fatalf("retry %+v", pending)
	}
	if _, ok := s.Pending(); ok {
		t.Fatal("intermediate failure queued output")
	}
	// Pin the gate in the future independently of how long a slow test runner took.
	next := s.cloneSchedules()
	next.Runs[0].RetryAt = time.Now().Add(time.Hour)
	check(t, s.saveSchedules(next))
	claim(false)
	check(t, s.ForceRetryReady(id))
	claim(true)
	photo := PhotoAttachment{RemoteURL: "https://example.org/a.png", Caption: "example"}
	check(t, s.FinishRunWithPhotos(id, "succeeded", []string{"final"}, []PhotoAttachment{photo}))
	for i := 0; i < 2; i++ {
		s, err = Open(s.dir, nil)
		check(t, err)
		check(t, s.RecoverRuns())
		reply, ok := s.Pending()
		if !ok || reply.ID != id || reply.Next != i || reply.Total() != 2 || !slices.Equal(reply.Photos, []PhotoAttachment{photo}) || !slices.Equal(reply.Parts, []string{"final"}) {
			t.Fatalf("cursor %d: %+v", i, reply)
		}
		check(t, s.Delivered(id))
	}
	s, err = Open(s.dir, nil)
	check(t, err)
	if reply, ok := s.Pending(); ok {
		t.Fatalf("replayed %+v", reply)
	}
}

func TestScheduleRetentionWithPartialPhotoReply(t *testing.T) {
	s, owner, at := scheduleFixture(t)
	v := addSchedule(t, s, owner, at, "agent", "daily")
	check(t, s.ScanDue(at))
	next := s.cloneSchedules()
	partial := &next.Runs[0]
	partial.Status = "succeeded"
	partial.Photos = []PhotoAttachment{{RemoteURL: "https://example.org/image"}}
	partial.Parts = []string{"unsent"}
	partial.Next = 1
	id := partial.ID
	// Seed a valid ledger exactly at the terminal-history cap. Each subsequent delivery
	// crosses the cap and exercises pruning through the outbox API.
	for i := 1; i <= retainedRuns+2; i++ {
		due := at.Add(time.Duration(i) * time.Hour)
		run := ScheduledRun{ID: fmt.Sprintf("schedule:%s:%s", v.ID, due.Format(time.RFC3339Nano)), ScheduleID: v.ID, Route: owner, Kind: "agent", Text: "history", ScheduledAt: due, Status: "succeeded"}
		switch i {
		case 1, 2:
			run.Photos = partial.Photos
			if i == 2 {
				run.Parts = []string{"delivered caption"}
			}
			run.Next = run.Total()
		case retainedRuns + 1, retainedRuns + 2:
			run.Parts = []string{"trigger"}
		}
		next.Runs = append(next.Runs, run)
	}
	check(t, s.saveSchedules(next))
	reply, ok := s.Pending()
	if !ok || reply.ID != id || reply.Next != 1 {
		t.Fatalf("at cap: %+v", reply)
	}
	check(t, s.DeferReply(id))
	for _, run := range next.Runs[len(next.Runs)-2:] {
		check(t, s.Delivered(run.ID))
	}
	s, err := Open(s.dir, nil)
	check(t, err)
	// Deferring moves the partial reply behind older completed records.
	reply, ok = s.Pending()
	if !ok || reply.ID != id || reply.Next != 1 {
		t.Fatalf("deferred partial: %+v", reply)
	}
	// With the partial run first, prune the two oldest fully delivered runs.
	check(t, s.saveSchedules(next))
	for _, run := range next.Runs[len(next.Runs)-2:] {
		check(t, s.Delivered(run.ID))
	}
	s, err = Open(s.dir, nil)
	check(t, err)
	reply, ok = s.Pending()
	if !ok || reply.ID != id || reply.Next != 1 || !slices.Equal(reply.Parts, []string{"unsent"}) {
		t.Fatalf("partial reply after restart: %+v", reply)
	}
	if got := len(s.schedules.Runs); got != retainedRuns+1 {
		t.Fatalf("retained %d runs, want %d completed and one partial", got, retainedRuns)
	}
	for _, run := range s.schedules.Runs {
		if run.ID == next.Runs[1].ID || run.ID == next.Runs[2].ID {
			t.Fatalf("fully delivered run still retained: %s", run.ID)
		}
	}
}

func TestScheduleTextMatchThresholds(t *testing.T) {
	s, owner, at := scheduleFixture(t)
	v, err := s.CreateSchedule(Schedule{Route: owner, Kind: "agent", Text: "olive bread lemon soup", Repeat: "daily", Timezone: "UTC", At: at}, at.Add(-time.Hour))
	check(t, err)
	for _, tc := range []struct {
		query string
		want  bool
	}{
		{"", true}, {"LEMON Soup", true}, {"lemon, olive!", true}, {"olive soup different words", true}, {"bread soup olive extra words", true}, {"olive olive olive", false}, {"xy zz", false},
	} {
		got := s.FindMatchingSchedules(owner, tc.query)
		if tc.want && (len(got) != 1 || got[0].ID != v.ID) || !tc.want && len(got) != 0 {
			t.Errorf("query %q: %+v", tc.query, got)
		}
	}
}

func TestScheduleRecoveredAgentAtRetryLimit(t *testing.T) {
	s, owner, at := scheduleFixture(t)
	v := addSchedule(t, s, owner, at, "agent", "daily")
	check(t, s.ScanDue(at))
	id := "schedule:" + v.ID + ":" + at.Format(time.RFC3339Nano)
	for attempt := 0; attempt <= MaxScheduleRetries; attempt++ {
		if attempt > 0 {
			check(t, s.ForceRetryReady(id))
		}
		ok, err := s.ClaimRun(id)
		check(t, err)
		if !ok {
			t.Fatalf("claim at attempt %d", attempt)
		}
		if attempt < MaxScheduleRetries {
			check(t, s.FinishRun(id, "failed", nil))
		}
	}
	s, err := Open(s.dir, nil)
	check(t, err)
	check(t, s.RecoverRuns())
	check(t, s.RecoverRuns())
	_, runs := s.ListSchedules(owner)
	if len(runs) != 1 || runs[0].Status != "interrupted" || runs[0].Attempts != MaxScheduleRetries || !runs[0].RetryAt.IsZero() {
		t.Fatalf("recovered runs %+v", runs)
	}
	reply, ok := s.Pending()
	if !ok || reply.ID != id || !slices.Equal(reply.Parts, []string{"Scheduled task interrupted by restart; retries exhausted: " + v.ID}) {
		t.Fatalf("reply %+v", reply)
	}
}
