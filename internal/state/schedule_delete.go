package state

import (
	"fmt"
	"log"
	"strings"
	"time"

	"q-agent/internal/platform"
)

// scheduleMemoryMatches is the conservative matcher for anti-resurrection
// scrubbing (issue #64 cause #6). Unlike scheduleTextsMatch (used for
// delete-by-text), it requires exact normalized equality or a normalized
// substring with a minimum length, so deleting "Remind Alex about the Acme
// Corp invoice" does not erase "User's name is Alex; they work at Acme Corp".
// Callers restrict scrubbing to recurring agent tasks as documented.
func scheduleMemoryMatches(entryText, scheduleText string) bool {
	na, nt := normalizeScheduleText(entryText), normalizeScheduleText(scheduleText)
	if na == "" || nt == "" {
		return false
	}
	if na == nt {
		return true
	}
	if len(nt) >= 10 && strings.Contains(na, nt) {
		return true
	}
	if len(na) >= 10 && strings.Contains(nt, na) {
		return true
	}
	return false
}

// RecentTombstoneMatch reports whether an exact-text tombstone younger than
// 24h exists in this chat for the same user. It backs the create-time guard
// so TextHash is compared, not merely written. Only recurring agent
// tombstones are considered; reminder/once recreation is routine.
func (s *Store) RecentTombstoneMatch(owner platform.Message, text string) (DeletedSchedule, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return findRecentTombstoneLocked(s.schedules.Deleted, owner, scheduleTextHash(text), time.Now())
}

func findRecentTombstoneLocked(deleted []DeletedSchedule, owner platform.Message, wantHash string, now time.Time) (DeletedSchedule, bool) {
	for _, d := range deleted {
		if d.Kind != "agent" || d.Repeat == "once" {
			continue
		}
		if now.Sub(d.DeletedAt) > recentDeleteWindow {
			continue
		}
		// Tombstones are chat-scoped (sameChatUser) while the ledger display
		// is topic-scoped (sameOwner): stopping in one topic guards
		// silent recreation from any sibling topic in the same chat.
		if !sameChatUser(d.Route, owner) {
			continue
		}
		if d.TextHash == wantHash {
			return d, true
		}
	}
	return DeletedSchedule{}, false
}

// ClearRecentTombstones removes 24h tombstones matching the exact text in this
// chat for the same user. It is a low-level helper for direct Store users;
// the schedule_create confirm_recreate path uses CreateScheduleConfirmed so
// the guard is consumed atomically with the create.
func (s *Store) ClearRecentTombstones(owner platform.Message, text string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := scheduleTextHash(text)
	kept := make([]DeletedSchedule, 0, len(s.schedules.Deleted))
	removed := 0
	for _, d := range s.schedules.Deleted {
		if d.TextHash == want && sameChatUser(d.Route, owner) && time.Since(d.DeletedAt) <= recentDeleteWindow {
			removed++
			continue
		}
		kept = append(kept, d)
	}
	if removed == 0 {
		return 0, nil
	}
	next := s.cloneSchedules()
	next.Deleted = kept
	if err := s.saveSchedules(next); err != nil {
		return 0, err
	}
	return removed, nil
}

// DeleteSchedulesResult reports a deterministic multi-delete for issue #64
// acceptance: which IDs died, how many pending runs were cancelled, and how
// many long-term notes were scrubbed. Running attempts are cancelled when
// their parent schedule is gone (see ClaimRun/FinishRun/RecoverRuns guards);
// pending runs are always cancelled. NotFound lists requested IDs that were
// not live in this topic (for partial-delete proof).
type DeleteSchedulesResult struct {
	Deleted               []Schedule
	PendingCancelled      int
	MemoryNotesRemoved    int
	MemoryPendingRemoved  int
	MemoryRemovedPreviews []string
	NotFound              []string
}

// DeleteSchedules atomically deletes every listed ID owned by this
// topic+user, cancels their pending runs, appends tombstones, and scrubs
// matching long-term notes + pending journal sources so the next digest
// cannot resurrect them. It returns the deleted schedules for reply proof.
// Partial deletes succeed with NotFound listing the missing IDs instead of
// hiding failures.
func (s *Store) DeleteSchedules(owner platform.Message, ids []string) (DeleteSchedulesResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	var want []string
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		want = append(want, id)
	}
	if len(want) == 0 {
		return DeleteSchedulesResult{}, fmt.Errorf("id, ids, or text is required")
	}
	next := s.cloneSchedules()
	var deleted []Schedule
	remaining := make([]Schedule, 0, len(next.Schedules))
	wantSet := make(map[string]bool, len(want))
	for _, id := range want {
		wantSet[id] = true
	}
	for _, v := range next.Schedules {
		if wantSet[v.ID] && sameOwner(v.Route, owner) {
			deleted = append(deleted, v)
			continue
		}
		remaining = append(remaining, v)
	}
	if len(deleted) == 0 {
		// Wrong-topic hint: name the owning topic instead of letting the
		// model claim success.
		for _, id := range want {
			if route, ok := s.ownerTopicForSchedule(id, owner); ok {
				if sameChatUser(route, owner) {
					return DeleteSchedulesResult{}, fmt.Errorf("schedule %s lives in topic %d, not in this topic %d for this user; go there or delete there", id, route.TopicID, owner.TopicID)
				}
				return DeleteSchedulesResult{}, fmt.Errorf("schedule not found in this conversation for this user")
			}
		}
		// No ID matched at all: hint at cross-topic existence when relevant.
		other := 0
		for _, v := range next.Schedules {
			if sameChatUser(v.Route, owner) && isLiveSchedule(v) {
				other++
			}
		}
		if other > 0 {
			return DeleteSchedulesResult{}, fmt.Errorf("schedule not found in this conversation for this user; %d schedule(s) exist in other topic(s) of this chat for you", other)
		}
		return DeleteSchedulesResult{}, fmt.Errorf("schedule not found in this conversation for this user")
	}
	// Partial-delete proof: report requested IDs that were not live here.
	var notFound []string
	deletedSet := make(map[string]bool, len(deleted))
	for _, v := range deleted {
		deletedSet[v.ID] = true
	}
	for _, id := range want {
		if !deletedSet[id] {
			notFound = append(notFound, id)
		}
	}
	next.Schedules = remaining
	pendingCancelled := 0
	delSet := make(map[string]bool, len(deleted))
	for _, v := range deleted {
		delSet[v.ID] = true
	}
	for i := range next.Runs {
		if delSet[next.Runs[i].ScheduleID] && next.Runs[i].Status == "pending" {
			next.Runs[i].Status = "cancelled"
			pendingCancelled++
		}
	}
	now := time.Now()
	for _, v := range deleted {
		// Tombstone route keeps only the ownership tuple (platform/chat/
		// topic/user); input-only fields (text, update/message IDs, images)
		// are never persisted, matching CreateSchedule's stripping.
		next.Deleted = append(next.Deleted, DeletedSchedule{
			Route:       platform.Message{Platform: v.Route.Platform, ChatID: v.Route.ChatID, TopicID: v.Route.TopicID, UserID: v.Route.UserID},
			TextHash:    scheduleTextHash(v.Text),
			TextPreview: schedulePreviewText(v.Text),
			DeletedAt:   now,
			Repeat:      v.Repeat,
			Kind:        v.Kind,
		})
	}
	// Anti-resurrection: scrub matching long-term notes + pending sources
	// in this chat so past discussion cannot rebuild the schedule. Only
	// recurring agent tasks scrub, using the conservative exact/substring
	// matcher (see scheduleMemoryMatches).
	var texts []string
	for _, v := range deleted {
		if v.Kind == "agent" && v.Repeat != "once" {
			texts = append(texts, v.Text)
		}
	}
	// Save schedules first; memory second. Stop stays reliable when memory
	// scrub fails: schedules are already deleted, so return success and keep
	// the scrub best-effort.
	if err := s.saveSchedules(next); err != nil {
		return DeleteSchedulesResult{}, err
	}
	memKey := owner.WorkspaceKey()
	mem, err := s.loadMemory(memKey)
	if err != nil {
		return DeleteSchedulesResult{Deleted: deleted, PendingCancelled: pendingCancelled, NotFound: notFound}, nil
	}
	eRemoved, pRemoved, previews := filterScheduleMemory(&mem, texts)
	if eRemoved > 0 || pRemoved > 0 {
		mem.Revision++
		if err := s.writeMemory(memKey, mem); err != nil {
			log.Printf("[SCHEDULE] memory scrub after delete failed: %v", err)
			return DeleteSchedulesResult{Deleted: deleted, PendingCancelled: pendingCancelled, NotFound: notFound}, nil
		}
	}
	return DeleteSchedulesResult{Deleted: deleted, PendingCancelled: pendingCancelled, MemoryNotesRemoved: eRemoved, MemoryPendingRemoved: pRemoved, MemoryRemovedPreviews: previews, NotFound: notFound}, nil
}

// filterScheduleMemory removes distilled notes and pending journal sources
// whose text conservatively matches a deleted recurring agent task (exact
// normalized equality or normalized substring). It returns removed counts
// plus up to 5 entry previews for logging, and updates loss counters. The
// caller owns Revision bump + persistence.
func filterScheduleMemory(mem *ChatMemory, texts []string) (int, int, []string) {
	if len(texts) == 0 {
		return 0, 0, nil
	}
	var previews []string
	keptEntries := mem.Entries[:0]
	removedEntries := 0
	var removedBytes uint64
	for _, e := range mem.Entries {
		hit := false
		for _, t := range texts {
			if scheduleMemoryMatches(e.Text, t) {
				hit = true
				break
			}
			for _, k := range e.Keys {
				if scheduleMemoryMatches(k, t) {
					hit = true
					break
				}
			}
			if hit {
				break
			}
		}
		if hit {
			removedEntries++
			removedBytes += uint64(len(e.Text))
			if len(previews) < 5 {
				previews = append(previews, sanitizeScheduleLine(UTF8Prefix(e.Text, 80)))
			}
			continue
		}
		keptEntries = append(keptEntries, e)
	}
	if removedEntries > 0 {
		for i := len(keptEntries); i < len(mem.Entries); i++ {
			mem.Entries[i] = MemoryEntry{}
		}
		mem.Entries = keptEntries
		mem.Loss.DroppedNotes += uint64(removedEntries)
		mem.Loss.DroppedNoteBytes += removedBytes
	}
	keptPending := mem.Pending[:0]
	removedPending := 0
	var pendingBytes uint64
	for _, p := range mem.Pending {
		hit := false
		for _, t := range texts {
			if scheduleMemoryMatches(p.Transcript, t) {
				hit = true
				break
			}
		}
		if hit {
			removedPending++
			pendingBytes += uint64(len(p.Transcript))
			continue
		}
		keptPending = append(keptPending, p)
	}
	if removedPending > 0 {
		for i := len(keptPending); i < len(mem.Pending); i++ {
			mem.Pending[i] = SourceEvent{}
		}
		mem.Pending = keptPending
		mem.Loss.LostEvents += uint64(removedPending)
		mem.Loss.LostBytes += pendingBytes
	}
	return removedEntries, removedPending, previews
}

// DeleteSchedulesMatching resolves a free-text stop request to every live ID
// whose text matches (exact + fuzzy) and deletes them atomically. One "stop
// X" removes near-duplicates without N round trips.
func (s *Store) DeleteSchedulesMatching(owner platform.Message, query string) (DeleteSchedulesResult, error) {
	// Reuse the shared matchers to avoid duplicated scope logic.
	matched := s.FindMatchingSchedules(owner, query)
	if len(matched) == 0 {
		if other, _ := s.CrossTopicScheduleInfo(owner); other > 0 {
			return DeleteSchedulesResult{}, fmt.Errorf("no matching schedules in this topic for this user; %d schedule(s) exist in other topic(s) of this chat for you", other)
		}
		return DeleteSchedulesResult{}, fmt.Errorf("no matching schedules in this topic for this user")
	}
	ids := make([]string, 0, len(matched))
	for _, v := range matched {
		ids = append(ids, v.ID)
	}
	return s.DeleteSchedules(owner, ids)
}
func (s *Store) DeleteSchedule(owner platform.Message, id string) error {
	res, err := s.DeleteSchedules(owner, []string{id})
	if err != nil {
		return err
	}
	if len(res.Deleted) == 0 {
		return fmt.Errorf("schedule not found in this conversation for this user")
	}
	return nil
}
