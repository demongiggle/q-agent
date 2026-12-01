package state

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func (s *Store) validateSchedules() error {
	if s.schedules.Version != 0 && s.schedules.Version != ScheduleLedgerVersion {
		return fmt.Errorf("unsupported schedules version %d", s.schedules.Version)
	}
	ids := map[string]bool{}
	for _, v := range s.schedules.Schedules {
		if err := validateSchedule(v); err != nil {
			return err
		}
		if v.ID == "" || ids[v.ID] {
			return fmt.Errorf("invalid schedule ID")
		}
		ids[v.ID] = true
	}
	for _, d := range s.schedules.Deleted {
		if strings.TrimSpace(d.TextHash) == "" || d.DeletedAt.IsZero() {
			return fmt.Errorf("invalid deleted schedule tombstone")
		}
		if d.Route.Platform != "telegram" || d.Route.ChatID == 0 || d.Route.UserID == 0 {
			return fmt.Errorf("invalid deleted schedule owner")
		}
	}
	ids = map[string]bool{}
	for _, r := range s.schedules.Runs {
		if !strings.HasPrefix(r.ID, "schedule:") || ids[r.ID] || r.Next < 0 || r.Next > r.Total() {
			return fmt.Errorf("invalid scheduled run")
		}
		if r.ScheduleID == "" || r.ScheduledAt.IsZero() || r.ID != "schedule:"+r.ScheduleID+":"+r.ScheduledAt.UTC().Format(time.RFC3339Nano) || (r.Kind != "agent" && r.Kind != "reminder") || r.Route.Platform != "telegram" || r.Route.ChatID == 0 || r.Route.UserID == 0 || strings.TrimSpace(r.Text) == "" || len(r.Text) > 8192 {
			return fmt.Errorf("invalid scheduled run payload")
		}
		if len(r.Photos) > 10 {
			return fmt.Errorf("invalid scheduled run")
		}
		for _, ph := range r.Photos {
			if (ph.LocalPath == "") == (ph.RemoteURL == "") {
				return fmt.Errorf("invalid scheduled run")
			}
		}
		ids[r.ID] = true
		if r.Attempts < 0 || r.Attempts > MaxScheduleRetries {
			return fmt.Errorf("invalid run attempts")
		}
		if !r.RetryAt.IsZero() && r.Status != "pending" {
			return fmt.Errorf("invalid run retry state")
		}
		switch r.Status {
		case "pending", "running", "succeeded", "failed", "interrupted", "missed", "cancelled":
		default:
			return fmt.Errorf("invalid run status")
		}
	}
	return nil
}

// migrateSchedules upgrades a legacy schedules.json (no version field) in
// place for issue #64. It preserves IDs, At/Timezone anchors, NextRunAt,
// Attempts/RetryAt, and cancelled runs; it never re-queues done one-shots or
// recomputes recurrences. The ledger is derived, so near-duplicates stay
// separate IDs. Re-running after a crash is a no-op via the version marker.
// New fields stay additive/omitempty so downgraded binaries ignore them.
func (s *Store) migrateSchedules() error {
	if s.schedules.Version != 0 {
		return nil
	}
	path := filepath.Join(s.dir, "schedules.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			s.schedules.Version = ScheduleLedgerVersion
			return nil
		}
		return err
	}
	if len(data) == 0 {
		s.schedules.Version = ScheduleLedgerVersion
		return nil
	}
	// Backup before first migration. Keep Atomic write semantics below.
	stamp := time.Now().UTC().Format("20060102-150405")
	bak := filepath.Join(s.dir, "schedules.json.bak."+stamp)
	if err := os.WriteFile(bak, data, 0600); err != nil {
		return err
	}
	if err := SyncDir(s.dir); err != nil {
		return err
	}
	pruneScheduleBackups(s.dir)
	once, repeat := 0, 0
	for _, v := range s.schedules.Schedules {
		if v.Repeat == "once" {
			once++
		} else {
			repeat++
		}
	}
	runs := len(s.schedules.Runs)
	next := s.cloneSchedules()
	next.Version = ScheduleLedgerVersion
	// Prune only fully-delivered terminal runs per the existing
	// retainedRuns rule; saveSchedules enforces the bound. Everything else
	// (pending/running/cancelled, Attempts/RetryAt, Missed) is preserved.
	if err := s.saveSchedules(next); err != nil {
		return err
	}
	log.Printf("[SCHEDULE] migrated %d once + %d repeat, %d runs carried (backup %s)", once, repeat, runs, bak)
	return nil
}

// pruneScheduleBackups keeps the newest 5 migration backups so one upgrade
// does not accumulate .bak files forever. Best-effort: failures are ignored.
func pruneScheduleBackups(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var baks []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "schedules.json.bak.") {
			baks = append(baks, filepath.Join(dir, e.Name()))
		}
	}
	if len(baks) <= 5 {
		return
	}
	sort.Strings(baks)
	for _, old := range baks[:len(baks)-5] {
		_ = os.Remove(old)
	}
}
