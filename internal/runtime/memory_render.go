package runtime

import (
	"sort"
	"strings"
	"time"
	"unicode"

	"q-agent/internal/state"
)

const memoryHeading = "Long-term memory for this chat (distilled nightly, newest last):\n"
const pendingMemoryHeading = "Unconsolidated notes (not yet digested, may contain noise):\n"

// memoryText reserves the entire format and favors high-signal notes. Partial
// notes are trimmed on UTF-8 boundaries; impossible minimum formats yield no
// context.
func memoryText(mem state.ChatMemory, limit int) string {
	return renderMemoryEntries(mem, limit, memoryHeading, nil)
}

// renderMemoryText keeps the historic newest-first truncation order for
// callers that need byte-stable output (tests). New prompt paths should use
// renderMemoryEntries scoring instead.
func renderMemoryText(mem state.ChatMemory, limit int, heading string) string {
	return legacyRenderMemoryText(mem, limit, heading)
}

func legacyRenderMemoryText(mem state.ChatMemory, limit int, heading string) string {
	if len(mem.Entries) == 0 || limit <= len(heading) {
		return ""
	}
	remaining := limit - len(heading)
	var lines []string
	for i := len(mem.Entries) - 1; i >= 0; i-- {
		prefix := "- [" + mem.Entries[i].Date + "] "
		separator := 0
		if len(lines) > 0 {
			separator = 1
		}
		available := remaining - len(prefix) - separator
		if available <= 0 {
			break
		}
		text := state.UTF8Prefix(mem.Entries[i].Text, available)
		if text == "" {
			break
		}
		line := prefix + text
		lines = append([]string{line}, lines...)
		remaining -= len(line) + separator
	}
	if len(lines) == 0 {
		return ""
	}
	return heading + strings.Join(lines, "\n")
}

// renderMemoryEntries selects top-scoring notes within budget (issue #34
// Phase 2) and prints them chronologically. Scoring prefers pinned,
// high-importance, kind-weighted, query-matching, recent notes.
func renderMemoryEntries(mem state.ChatMemory, limit int, heading string, tokens map[string]bool) string {
	if len(mem.Entries) == 0 || limit <= len(heading) {
		return ""
	}
	ranked := rankMemoryEntries(mem.Entries, tokens)
	remaining := limit - len(heading)
	type picked struct {
		e    state.MemoryEntry
		text string
	}
	var selected []picked
	for idx, e := range ranked {
		prefix := memoryEntryPrefix(e)
		separator := 0
		if len(selected) > 0 {
			separator = 1
		}
		available := remaining - len(prefix) - separator
		if available <= 0 {
			// Legacy semantics: when the highest-signal note cannot fit,
			// emit nothing rather than substituting a lower-signal note.
			if idx == 0 {
				return ""
			}
			continue
		}
		text := state.UTF8Prefix(e.Text, available)
		if text == "" {
			if idx == 0 {
				return ""
			}
			continue
		}
		selected = append(selected, picked{e: e, text: text})
		remaining -= len(prefix) + len(text) + separator
	}
	if len(selected) == 0 {
		return ""
	}
	// Chronological display keeps diffs stable; score decides admission.
	sort.Slice(selected, func(a, b int) bool {
		if selected[a].e.Date != selected[b].e.Date {
			return selected[a].e.Date < selected[b].e.Date
		}
		return selected[a].text < selected[b].text
	})
	lines := make([]string, 0, len(selected))
	for _, s := range selected {
		lines = append(lines, memoryEntryPrefix(s.e)+s.text)
	}
	return heading + strings.Join(lines, "\n")
}

func memoryEntryPrefix(e state.MemoryEntry) string {
	var b strings.Builder
	b.WriteString("- [")
	b.WriteString(e.Date)
	b.WriteString("]")
	if e.Kind != "" && e.Kind != "fact" {
		b.WriteString("[" + e.Kind + "]")
	}
	if e.Pinned {
		b.WriteString("[pinned]")
	}
	if e.EffectiveImportance() != 3 {
		b.WriteString("[!" + itoa(e.EffectiveImportance()) + "]")
	}
	b.WriteString(" ")
	return b.String()
}

// scoreMemoryEntry ranks notes: pinned dominates, then kind weight, then
// importance, then query key/text hits, then recency.
func scoreMemoryEntry(e state.MemoryEntry, tokens map[string]bool, now time.Time) int {
	score := 0
	if e.Pinned {
		score += 40
	}
	switch state.NormalizeMemoryKind(e.Kind) {
	case "preference":
		score += 10
	case "project":
		score += 8
	case "decision":
		score += 5
	case "lesson":
		score += 4
	default:
		score += 2
	}
	score += e.EffectiveImportance() * 3
	if len(tokens) > 0 {
		lower := strings.ToLower(e.Text)
		hits := 0
		for _, k := range e.Keys {
			if tokens[strings.ToLower(k)] {
				score += 3
				hits++
			}
		}
		for t := range tokens {
			if len(t) >= 2 && strings.Contains(lower, t) {
				hits++
			}
		}
		if hits > 0 {
			score += 1
			if hits > 4 {
				score += 2
			}
		}
		_ = hits
	}
	if d, err := time.Parse("2006-01-02", e.Date); err == nil {
		if age := now.Sub(d); age >= 0 && age < 30*24*time.Hour {
			score += 2
		}
	} else if strings.TrimSpace(e.Date) != "" {
		score += 1
	}
	return score
}

func rankMemoryEntries(entries []state.MemoryEntry, tokens map[string]bool) []state.MemoryEntry {
	now := time.Now()
	type scored struct {
		e     state.MemoryEntry
		score int
		idx   int
	}
	tmp := make([]scored, 0, len(entries))
	for i, e := range entries {
		tmp = append(tmp, scored{e: e, score: scoreMemoryEntry(e, tokens, now), idx: i})
	}
	sort.Slice(tmp, func(a, b int) bool {
		if tmp[a].score != tmp[b].score {
			return tmp[a].score > tmp[b].score
		}
		return tmp[a].idx > tmp[b].idx
	})
	out := make([]state.MemoryEntry, 0, len(tmp))
	for _, s := range tmp {
		out = append(out, s.e)
	}
	return out
}

func topMemoryEntry(mem state.ChatMemory, tokens map[string]bool) state.MemoryEntry {
	ranked := rankMemoryEntries(mem.Entries, tokens)
	return ranked[0]
}

func queryTokens(query string) map[string]bool {
	tokens := map[string]bool{}
	for _, w := range strings.Fields(strings.ToLower(query)) {
		w = strings.Trim(w, ".,!?;:\"'()[]{}<>/-_+*=|@#$%^&~`")
		if len(w) < 2 || len(w) > 32 {
			continue
		}
		tokens[w] = true
		if len(tokens) >= 32 {
			return tokens
		}
	}
	// Chinese questions often contain no spaces. Keep adjacent Han pairs
	// searchable even when the whole sentence exceeds the word byte cap.
	var prior rune
	for _, r := range query {
		if unicode.Is(unicode.Han, r) {
			if prior != 0 {
				tokens[string([]rune{prior, r})] = true
			}
			prior = r
		} else {
			prior = 0
		}
		if len(tokens) >= 32 {
			return tokens
		}
	}
	return tokens
}

// renderPendingText injects the newest unconsolidated journal (latest 2
// sources) so same-day facts are readable before the digest runs.
func renderPendingText(pending []state.SourceEvent, limit int, heading string) string {
	if len(pending) == 0 || limit <= len(heading) {
		return ""
	}
	n := len(pending)
	if n > 2 {
		pending = pending[n-2:]
		n = 2
	}
	remaining := limit - len(heading)
	var lines []string
	// Allocate newest first so a long older exchange cannot hide a correction.
	for i := len(pending) - 1; i >= 0; i-- {
		ev := pending[i]
		label := "- [pending " + ev.At.Format(time.RFC3339) + "] "
		separator := 0
		if len(lines) > 0 {
			separator = 1
		}
		available := remaining - len(label) - separator
		if available <= 0 {
			continue
		}
		snippet := state.UTF8Prefix(strings.TrimSpace(ev.Transcript), available)
		if snippet == "" {
			continue
		}
		// Single-line the snippet so one long transcript cannot flood the prompt.
		snippet = strings.Join(strings.Fields(snippet), " ")
		lines = append([]string{label + snippet}, lines...)
		remaining -= len(label) + len(snippet) + separator
	}
	if len(lines) == 0 {
		return ""
	}
	return heading + strings.Join(lines, "\n")
}
