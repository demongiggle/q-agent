package runtime

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"q-agent/internal/llm"
	"q-agent/internal/redaction"
	"q-agent/internal/state"
)

const digestTranscriptCap = 20000

// splitDigestFragments splits text into labeled fragments, each within cap
// bytes. It always makes progress, even for oversized labels or multi-byte
// runes wider than the remaining budget, so callers cannot loop forever.
func splitDigestFragments(text string, labelFor func(n int) string, cap int) []string {
	var fragments []string
	for len(text) > 0 {
		label := labelFor(len(fragments) + 1)
		avail := cap - len(label)
		if avail < 4 {
			// Reserve room for one rune; labels are small in practice.
			label = state.UTF8Prefix(label, cap-4)
			avail = cap - len(label)
		}
		if avail <= 0 {
			_, size := utf8.DecodeRuneInString(text)
			if size <= 0 || size > len(text) {
				size = 1
			}
			fragments = append(fragments, label+text[:size])
			text = text[size:]
			continue
		}
		chunk := state.UTF8Prefix(text, avail)
		if chunk == "" {
			_, size := utf8.DecodeRuneInString(text)
			if size <= 0 || size > len(text) {
				size = 1
			}
			chunk = text[:size]
		}
		fragments = append(fragments, label+chunk)
		text = text[len(chunk):]
	}
	return fragments
}

// digestBatch packs complete sources in sequence order. An exceptional large
// source is processed as a group of labeled UTF-8 fragments in one transaction.
func (r *Runtime) digestBatch(mem state.ChatMemory) ([]string, int) {
	var b strings.Builder
	count := 0
	for _, event := range mem.Pending {
		text := fmt.Sprintf("Source %d (%s), topic %d, %s:\n%s\n", event.Sequence, event.ID, event.Topic, event.At.Format(time.RFC3339), event.Transcript)
		text = r.Options.Redaction.Text(redaction.Remote, text)
		if b.Len()+len(text) > digestTranscriptCap {
			if count > 0 {
				break
			}
			labelFor := func(n int) string {
				return r.Options.Redaction.Text(redaction.Remote, fmt.Sprintf("Source %d, topic %d, fragment %d:\n", event.Sequence, event.Topic, n))
			}
			// A provider sees every fragment, including the final unprocessed tail.
			return splitDigestFragments(text, labelFor, digestTranscriptCap), 1
		}
		b.WriteString(text)
		count++
	}
	if count == 0 {
		return nil, 0
	}
	return []string{b.String()}, count
}

// distill asks the provider for durable memory notes without tools. The
// prompt requests strict JSON so notes arrive structured (kind/keys/
// importance) for dedup and retrieval; bullet fallback keeps old and small
// models working (see parseDistilledNotes).
func (r *Runtime) distill(ctx context.Context, provider llm.Provider, model, thinking, transcript string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, r.Config.TaskDuration())
	defer cancel()
	resp, err := provider.Complete(ctx, llm.Request{
		Model:    model,
		Thinking: thinking,
		Messages: []llm.Message{
			{Role: "system", Content: "Distill a day of chat history into durable long-term memory notes. Keep only lasting facts: user preferences, decisions made, project context with names and versions, and lessons from failures. Merge duplicates, update corrected preferences instead of adding a second note, drop one-off tool output and small talk. Never repeat secrets, tokens, or credentials. Reply in the same language the user uses most in the transcript. Reply with strict JSON only: an array of 0-8 objects like [{\"text\":\"...\",\"kind\":\"preference|project|decision|lesson|fact\",\"keys\":[\"keyword1\",\"keyword2\"],\"importance\":1-5}], no preamble, no code fences. importance 5 = lasting preference/identity, 1 = trivia."},
			{Role: "user", Content: transcript},
		},
		Tools:       nil,
		Temperature: 0.2,
	}, nil)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Message.Content), nil
}

// compactMemory compresses low-signal older notes first, preserving pinned
// notes and the newest entry verbatim. On summarization failure it returns the
// input unchanged so the caller's hard budget (importance-aware) still bounds
// disk; the error is reported but the digest still commits.
func (r *Runtime) compactMemory(ctx context.Context, provider llm.Provider, model, thinking string, mem state.ChatMemory, date string) (state.ChatMemory, bool, error) {
	if len(mem.Entries) <= 1 {
		return mem, false, nil
	}
	newest := mem.Entries[len(mem.Entries)-1]
	var pinnedOlder []state.MemoryEntry
	var compressible []state.MemoryEntry
	for _, e := range mem.Entries[:len(mem.Entries)-1] {
		if e.Pinned {
			pinnedOlder = append(pinnedOlder, e)
		} else {
			compressible = append(compressible, e)
		}
	}
	if len(compressible) == 0 {
		return mem, false, nil
	}
	var b strings.Builder
	for _, e := range compressible {
		label := e.Date
		if e.Kind != "" {
			label += "|" + e.Kind
		}
		b.WriteString("- [")
		b.WriteString(label)
		b.WriteString("] ")
		b.WriteString(e.Text)
		b.WriteString("\n")
	}
	ctx, cancel := context.WithTimeout(ctx, r.Config.TaskDuration())
	defer cancel()
	resp, err := provider.Complete(ctx, llm.Request{
		Model:    model,
		Thinking: thinking,
		Messages: []llm.Message{
			{Role: "system", Content: "Compress these older long-term memory notes into fewer lines, preserving every durable fact (preferences, decisions, project context, names). Never repeat secrets. Reply with short bullet lines using - markers, plain text, no preamble."},
			{Role: "user", Content: b.String()},
		},
		Tools:       nil,
		Temperature: 0.2,
	}, nil)
	if err != nil {
		return mem, false, err
	}
	summary := strings.TrimSpace(r.Store.RedactMemoryText(r.Options.Redaction.Text(redaction.Remote, resp.Message.Content)))
	if summary == "" {
		return mem, false, fmt.Errorf("empty compaction summary")
	}
	compactedNotes := parseDistilledNotes(summary, date)
	if len(compactedNotes) == 0 {
		compactedNotes = []state.MemoryEntry{{Date: date, Text: "Earlier notes (compacted):\n" + summary, Kind: "fact", Importance: 2}}
	} else if len(compactedNotes) == 1 && !strings.Contains(compactedNotes[0].Text, "compacted") {
		compactedNotes[0].Date = date
	}
	for _, note := range compactedNotes {
		if mem.Suppresses(note.Text) {
			return mem, false, nil
		}
	}
	out := append([]state.MemoryEntry(nil), pinnedOlder...)
	out = append(out, compactedNotes...)
	out = append(out, newest)
	mem.Entries = out
	compacted := mem
	return compacted, true, nil
}
