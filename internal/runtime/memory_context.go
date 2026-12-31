package runtime

import (
	"strings"
	"time"
	"unicode/utf8"

	"q-agent/internal/llm"
	"q-agent/internal/platform"
	"q-agent/internal/redaction"
	"q-agent/internal/state"
)

const fallbackMemoryContextBytes = 6000

func (r *Runtime) memoryHistory(m platform.Message, conv state.Conversation) []llm.Message {
	query := ""
	for i := len(conv.Pairs) - 1; i >= 0; i-- {
		if strings.TrimSpace(conv.Pairs[i].User) != "" {
			query = conv.Pairs[i].User
			break
		}
	}
	return r.memoryHistoryWithQuery(m, conv, query)
}

// memoryHistoryWithQuery injects consolidated notes plus the newest
// unconsolidated journal (issue #34 Phase 0): same-day preferences are
// readable before the nightly digest, explicitly marked as not yet digested.
func (r *Runtime) memoryHistoryWithQuery(m platform.Message, conv state.Conversation, query string) []llm.Message {
	return r.memoryHistoryWithin(m, conv, query, r.memoryContextBytes())
}

func (r *Runtime) memoryContextBytes() int {
	if r.Config.Memory.MaxContextBytes > 0 {
		return r.Config.Memory.MaxContextBytes
	}
	return fallbackMemoryContextBytes
}

func (r *Runtime) memoryHistoryWithin(m platform.Message, conv state.Conversation, query string, limit int) []llm.Message {
	return r.memoryHistoryAt(m, conv, query, limit, time.Now().In(memoryLocation(r.Config.Memory.Timezone)))
}

func (r *Runtime) memoryHistoryAt(m platform.Message, conv state.Conversation, query string, limit int, now time.Time) []llm.Message {
	history := append(r.companionConversationContext(m), conv.Messages()...)
	// Harness-owned live schedule ledger (issue #64): tiny, position-stable,
	// survives the 12-turn/32KB eviction because it lives in schedules.json,
	// not in Pairs. Empty ledger = block omitted, like check-in reference.
	scheduleMsg := r.scheduleLedgerMessage(m)
	if !r.Config.Memory.Enabled {
		if scheduleMsg == nil {
			return history
		}
		return append([]llm.Message{*scheduleMsg}, history...)
	}
	mem, err := r.Store.LoadMemory(m.WorkspaceKey())
	if err != nil {
		return history
	}
	// Redact the heading, date prefixes, and note text before allocation. A
	// second pass covers matches spanning formatting boundaries.
	heading := r.Options.Redaction.Text(redaction.Remote, memoryHeading)
	pendingHeading := r.Options.Redaction.Text(redaction.Remote, pendingMemoryHeading)
	tokens := queryTokens(query)
	today := now.Format(time.DateOnly)
	since := now.AddDate(0, 0, -6).Format(time.DateOnly)
	var selected []state.MemoryEntry
	for _, e := range r.remoteMemoryEntries(mem.Entries, now) {
		if !e.Pinned && e.Kind != "preference" {
			if _, err := time.Parse(time.DateOnly, e.Date); err != nil || e.Date < since || e.Date > today || memoryMatches(e, tokens) == 0 {
				continue
			}
		}
		e.Date = r.Options.Redaction.Text(redaction.Remote, e.Date)
		selected = append(selected, e)
	}
	mem.Entries = selected
	// Pending records survive failed or delayed digests. Only today's
	// exchanges belong under the same-day heading.
	var pending []state.SourceEvent
	for _, ev := range mem.Pending {
		ev.At = ev.At.In(now.Location())
		if !ev.At.After(now) && ev.At.Format(time.DateOnly) == today {
			pending = append(pending, ev)
		}
	}
	mem.Pending = pending
	pendingBudget := limit / 3
	if pendingBudget > 2000 {
		pendingBudget = 2000
	}
	if len(mem.Entries) == 0 {
		pendingBudget = limit
	}
	pendingText := renderPendingText(mem.Pending, pendingBudget, pendingHeading)
	entriesLimit := limit - len(pendingText)
	entriesText := renderMemoryEntries(mem, entriesLimit, heading, tokens)
	text := entriesText
	if pendingText != "" {
		if text != "" {
			text += "\n"
		}
		text += pendingText
	}
	filtered := r.Options.Redaction.Text(redaction.Remote, text)
	if len(filtered) > limit {
		// Redaction expanded the format: pending goes first, then fall back
		// to the single highest-signal note so the cap never sacrifices the
		// best fact for an older partial note.
		entriesText = renderMemoryEntries(mem, limit, heading, tokens)
		filtered = r.Options.Redaction.Text(redaction.Remote, entriesText)
		if len(filtered) > limit && len(mem.Entries) > 0 {
			top := topMemoryEntry(mem, tokens)
			mem.Entries = []state.MemoryEntry{top}
			entriesText = renderMemoryEntries(mem, limit, heading, tokens)
			filtered = r.Options.Redaction.Text(redaction.Remote, entriesText)
			for len(filtered) > limit && limit > 0 {
				limit -= len(filtered) - limit
				if limit <= len(heading) {
					return history
				}
				entriesText = renderMemoryEntries(mem, limit, heading, tokens)
				if entriesText == "" {
					return history
				}
				filtered = r.Options.Redaction.Text(redaction.Remote, entriesText)
			}
		}
	}
	text = filtered
	var prefix []llm.Message
	if scheduleMsg != nil {
		prefix = append(prefix, *scheduleMsg)
	}
	if strings.TrimSpace(text) != "" {
		prefix = append(prefix, llm.Message{Role: "system", Content: text})
	}
	if len(prefix) == 0 {
		return history
	}
	return append(prefix, history...)
}

// Redact before matching as well as rendering. The store may retain a
// copy of the original slices for recovery, so never edit them in place.
func (r *Runtime) remoteMemoryEntries(entries []state.MemoryEntry, now time.Time) []state.MemoryEntry {
	out := make([]state.MemoryEntry, 0, len(entries))
	for _, e := range entries {
		if e.Expired(now) {
			continue
		}
		e.Text = r.Options.Redaction.Text(redaction.Remote, e.Text)
		e.Kind = state.NormalizeMemoryKind(e.Kind)
		e.Keys = append([]string(nil), e.Keys...)
		for i, k := range e.Keys {
			e.Keys[i] = r.Options.Redaction.Text(redaction.Remote, k)
		}
		out = append(out, e)
	}
	return out
}

// scheduleLedgerMessage renders the harness-owned live schedule ledger for
// issue #64 as a stable, clearly labeled system block. It carries IDs plus
// one-line summaries so the model never has to guess after the turn closes,
// names sibling topics when this topic is empty, and warns against
// recreating recently deleted texts from past discussion or long-term
// memory. Empty returns nil so the caller omits the block.
func (r *Runtime) scheduleLedgerMessage(m platform.Message) *llm.Message {
	if r.Store == nil {
		return nil
	}
	raw := r.Store.ScheduleLedgerText(m)
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	filtered := raw
	if r.Options.Redaction != nil {
		filtered = r.Options.Redaction.Text(redaction.Remote, raw)
	}
	if strings.TrimSpace(filtered) == "" {
		return nil
	}
	// Bound the injected block so a full topic cannot blow the prompt: the
	// ledger already caps at 20 live + 20 recent lines, this is defense.
	filtered = truncateLedgerBlock(filtered, 4000)
	return &llm.Message{Role: "system", Content: filtered}
}

// truncateLedgerBlock caps s to limit bytes on a UTF-8 boundary.
func truncateLedgerBlock(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	cut := s[:limit]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "\n… (truncated; use schedule_list for full list)"
}
