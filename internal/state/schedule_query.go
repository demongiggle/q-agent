package state

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"q-agent/internal/platform"
)

// normalizeScheduleText folds a schedule/memory text for fuzzy comparison:
// lowercase, trim, collapse whitespace. Empty stays empty.
func normalizeScheduleText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

// scheduleTextHash is the tombstone key for issue #64 anti-resurrection.
// It hashes the normalized text so near-identical casing/whitespace still
// matches.
func scheduleTextHash(s string) string {
	sum := sha256.Sum256([]byte(normalizeScheduleText(s)))
	return hex.EncodeToString(sum[:])
}

func scheduleSignificantTokens(s string) []string {
	var out []string
	for _, w := range strings.Fields(strings.ToLower(s)) {
		// Strip common punctuation at the edges; keep the core token.
		w = strings.Trim(w, ".,;:!?\"'()[]{}<>-_/\\@#*+=|~`")
		if len(w) < 3 {
			continue
		}
		out = append(out, w)
	}
	return out
}

// scheduleTextsMatch reports exact, substring, or near-duplicate matches.
// It powers single-"stop" removal of near-duplicates (cause #4) and memory
// scrubbing (cause #6): one word or one minute of difference still matches
// when the token overlap is high.
func scheduleTextsMatch(a, b string) bool {
	na, nb := normalizeScheduleText(a), normalizeScheduleText(b)
	if na == "" || nb == "" {
		return false
	}
	if na == nb {
		return true
	}
	if strings.Contains(na, nb) || strings.Contains(nb, na) {
		return true
	}
	ta, tb := scheduleSignificantTokens(na), scheduleSignificantTokens(nb)
	if len(ta) == 0 || len(tb) == 0 {
		return false
	}
	set := make(map[string]bool, len(ta))
	for _, w := range ta {
		set[w] = true
	}
	common := 0
	for _, w := range tb {
		if set[w] {
			common++
			// Count each distinct token once.
			delete(set, w)
		}
	}
	if common >= 3 {
		return true
	}
	minLen := len(ta)
	if len(tb) < minLen {
		minLen = len(tb)
	}
	if minLen <= 3 {
		return common >= 2
	}
	// For longer texts, half the shorter side overlapping counts as near-duplicate.
	return common >= 2 && common*2 >= minLen
}

func sanitizeScheduleLine(s string) string {
	// Strip CR/LF/TAB so a schedule text cannot fabricate extra ledger lines
	// like "- deadbeef | agent daily | next ...". Collapse whitespace.
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return strings.Join(strings.Fields(s), " ")
}

func schedulePreviewText(text string) string {
	text = sanitizeScheduleLine(text)
	chars := []rune(text)
	if len(chars) > 40 {
		return string(chars[:40]) + "…"
	}
	return text
}

// isLiveSchedule reports whether a stored schedule belongs in the live
// ledger. One-shot schedules whose NextRunAt already advanced to zero are
// done: they must not linger as "live" and must not be re-created.
func isLiveSchedule(v Schedule) bool {
	if v.Repeat == "once" {
		return v.Paused || !v.NextRunAt.IsZero()
	}
	return true
}

// ListSchedules and DeleteSchedule are scoped to both topic and creating user.
func sameOwner(a, b platform.Message) bool {
	return a.ConversationKey() == b.ConversationKey() && a.UserID == b.UserID
}

// sameChatUser groups schedules for the cross-topic hint: same chat and
// same creating user, regardless of topic. Memory is chat-wide, so a stop
// said in the wrong topic must name the owning topic instead of claiming
// success.
func sameChatUser(a, b platform.Message) bool {
	return a.Platform == b.Platform && a.ChatID == b.ChatID && a.UserID == b.UserID
}

// The filter helpers below are lock-free over a snapshot slice so public
// methods (which lock) and ledger rendering (which already holds the lock)
// share one implementation instead of duplicating scope predicates.
func filterLiveSchedules(all []Schedule, owner platform.Message) []Schedule {
	var out []Schedule
	for _, v := range all {
		if sameOwner(v.Route, owner) && isLiveSchedule(v) {
			out = append(out, v)
		}
	}
	return out
}

func filterMatchingSchedules(all []Schedule, owner platform.Message, query string) []Schedule {
	var out []Schedule
	q := normalizeScheduleText(query)
	for _, v := range all {
		if !sameOwner(v.Route, owner) || !isLiveSchedule(v) {
			continue
		}
		if q == "" || scheduleTextsMatch(v.Text, query) {
			out = append(out, v)
		}
	}
	return out
}

func countCrossTopicSchedules(all []Schedule, owner platform.Message) (int, []int64, map[int64]int) {
	byTopic := map[int64]int{}
	for _, v := range all {
		if !isLiveSchedule(v) || !sameChatUser(v.Route, owner) {
			continue
		}
		if v.Route.ConversationKey() == owner.ConversationKey() {
			continue
		}
		byTopic[v.Route.TopicID]++
	}
	topics := make([]int64, 0, len(byTopic))
	total := 0
	for t, n := range byTopic {
		topics = append(topics, t)
		total += n
	}
	sort.Slice(topics, func(i, j int) bool { return topics[i] < topics[j] })
	return total, topics, byTopic
}
func (s *Store) ListSchedules(owner platform.Message) ([]Schedule, []ScheduledRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	schedules := []Schedule{}
	runs := []ScheduledRun{}
	for _, v := range s.schedules.Schedules {
		if sameOwner(v.Route, owner) {
			schedules = append(schedules, v)
		}
	}
	for _, v := range s.schedules.Runs {
		if sameOwner(v.Route, owner) {
			v.Parts = append([]string(nil), v.Parts...)
			v.Photos = append([]PhotoAttachment(nil), v.Photos...)
			runs = append(runs, v)
		}
	}
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].ScheduledAt.Before(runs[j].ScheduledAt) })
	if len(runs) > 20 {
		runs = runs[len(runs)-20:]
	}
	return schedules, runs
}

// LiveSchedules returns only ledger-live schedules for this topic+user:
// recurring schedules always, one-shots only while NextRunAt is still set.
// Done one-shots (NextRunAt zero) are excluded so they do not linger as
// "live" and cannot be resurrected.
func (s *Store) LiveSchedules(owner platform.Message) []Schedule {
	s.mu.Lock()
	defer s.mu.Unlock()
	return filterLiveSchedules(s.schedules.Schedules, owner)
}

// CrossTopicScheduleInfo counts live schedules in the same chat for the same
// user but in other topics. It powers the scope hint: stop said in the wrong
// topic must name the owning topic instead of claiming success.
func (s *Store) CrossTopicScheduleInfo(owner platform.Message) (int, []int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	total, topics, _ := countCrossTopicSchedules(s.schedules.Schedules, owner)
	return total, topics
}

// FindMatchingSchedules returns live schedules in this topic+user whose text
// matches the query (exact, substring, or near-duplicate token overlap). An
// empty query matches all live schedules so one "stop" can clear
// near-duplicates without N round trips.
func (s *Store) FindMatchingSchedules(owner platform.Message, query string) []Schedule {
	s.mu.Lock()
	defer s.mu.Unlock()
	return filterMatchingSchedules(s.schedules.Schedules, owner, query)
}

// ownerTopicForSchedule finds the owning topic of a schedule ID regardless of
// caller scope, for "wrong topic" error hints. Returns false when unknown.
func (s *Store) ownerTopicForSchedule(id string, owner platform.Message) (platform.Message, bool) {
	for _, v := range s.schedules.Schedules {
		if v.ID != id {
			continue
		}
		if sameChatUser(v.Route, owner) {
			return v.Route, true
		}
		return v.Route, false
	}
	return platform.Message{}, false
}

func scheduleExistsLocked(schedules []Schedule, id string) bool {
	for _, v := range schedules {
		if v.ID == id {
			return true
		}
	}
	return false
}

// ScheduleLedgerText renders the harness-owned live-ledger block that is
// auto-injected before every task in this topic (issue #64 proposal §2).
// It lists live IDs with one-line summaries plus recently deleted texts
// (do-not-recreate guard) and a cross-topic hint when this topic is empty
// but siblings are not. Empty returns "" so the caller omits the block,
// exactly like the check-in reference today.
func (s *Store) ScheduleLedgerText(owner platform.Message) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	live := filterLiveSchedules(s.schedules.Schedules, owner)
	sort.Slice(live, func(i, j int) bool {
		if live[i].NextRunAt.Equal(live[j].NextRunAt) {
			return live[i].ID < live[j].ID
		}
		return live[i].NextRunAt.Before(live[j].NextRunAt)
	})
	now := time.Now()
	var recent []DeletedSchedule
	for _, d := range s.schedules.Deleted {
		if now.Sub(d.DeletedAt) > recentDeleteWindow {
			continue
		}
		if !sameOwner(d.Route, owner) {
			continue
		}
		recent = append(recent, d)
	}
	otherCount, _, otherTopics := countCrossTopicSchedules(s.schedules.Schedules, owner)
	if len(live) == 0 && len(recent) == 0 && otherCount == 0 {
		return ""
	}
	var b strings.Builder
	if len(live) > 0 {
		fmt.Fprintf(&b, "Live schedules in this topic (%d):\n", len(live))
		shown := live
		truncated := 0
		if len(shown) > 20 {
			truncated = len(shown) - 20
			shown = shown[:20]
		}
		for _, v := range shown {
			next := v.NextRunAt.UTC().Format(time.RFC3339)
			if v.Paused {
				next = "paused"
			} else if v.NextRunAt.IsZero() {
				next = "done"
			}
			fmt.Fprintf(&b, "- %s | %s %s | next %s | %s\n", v.ID, v.Kind, v.Repeat, next, schedulePreviewText(v.Text))
		}
		if truncated > 0 {
			fmt.Fprintf(&b, "+ %d more (use schedule_list to see all).\n", truncated)
		}
	} else {
		b.WriteString("No live schedules in this topic.\n")
	}
	if otherCount > 0 {
		topics := make([]int64, 0, len(otherTopics))
		for t := range otherTopics {
			topics = append(topics, t)
		}
		sort.Slice(topics, func(i, j int) bool { return topics[i] < topics[j] })
		fmt.Fprintf(&b, "Note: %d schedule(s) exist in other topic(s) of this chat for you:", otherCount)
		for _, t := range topics {
			fmt.Fprintf(&b, " topic %d (%d)", t, otherTopics[t])
		}
		b.WriteString(". They are invisible to schedule_list here; go there or delete there.\n")
	}
	if len(recent) > 0 {
		sort.Slice(recent, func(i, j int) bool { return recent[i].DeletedAt.After(recent[j].DeletedAt) })
		b.WriteString("Recently deleted in this topic (do not recreate unless the current message explicitly asks):\n")
		shownRecent := recent
		truncatedRecent := 0
		if len(shownRecent) > 20 {
			truncatedRecent = len(shownRecent) - 20
			shownRecent = shownRecent[:20]
		}
		for _, d := range shownRecent {
			fmt.Fprintf(&b, "- %s %s | deleted %s | %s\n", d.Kind, d.Repeat, d.DeletedAt.UTC().Format(time.RFC3339), schedulePreviewText(d.TextPreview))
		}
		if truncatedRecent > 0 {
			fmt.Fprintf(&b, "+ %d more recently deleted (kept 7d).\n", truncatedRecent)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
