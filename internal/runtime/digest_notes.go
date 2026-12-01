package runtime

import (
	"encoding/json"
	"strings"

	"q-agent/internal/state"
)

// parseDistilledNotes converts a distill response into structured entries.
// Strict JSON is preferred; bullet/plain lines fall back to kind=fact,
// importance=3 so legacy prompts and small models keep working.
func parseDistilledNotes(raw, date string) []state.MemoryEntry {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if entries, ok := parseDistilledJSON(trimmed, date); ok {
		return entries
	}
	// Tolerate code fences around JSON.
	if extracted := extractBracketJSON(trimmed); extracted != "" {
		if entries, ok := parseDistilledJSON(extracted, date); ok {
			return entries
		}
	}
	var out []state.MemoryEntry
	for _, line := range strings.Split(trimmed, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		t = strings.TrimLeft(t, "-*•·> ")
		i := 0
		for i < len(t) && t[i] >= '0' && t[i] <= '9' {
			i++
		}
		if i > 0 && i < len(t) && (t[i] == '.' || t[i] == ')') {
			t = strings.TrimSpace(t[i+1:])
		}
		t = strings.TrimSpace(strings.Trim(t, "\"'"))
		if t == "" || strings.EqualFold(t, "[]") {
			continue
		}
		out = append(out, state.MemoryEntry{
			Date: date, Text: t, Kind: "fact",
			Keys: state.ExtractMemoryKeys(t), Importance: 3,
		})
		if len(out) >= 8 {
			break
		}
	}
	return out
}

func parseDistilledJSON(raw, date string) ([]state.MemoryEntry, bool) {
	var items []struct {
		Text       string   `json:"text"`
		Kind       string   `json:"kind"`
		Keys       []string `json:"keys"`
		Importance int      `json:"importance"`
	}
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, false
	}
	var out []state.MemoryEntry
	for _, it := range items {
		text := strings.TrimSpace(it.Text)
		if text == "" {
			continue
		}
		imp := it.Importance
		if imp < 1 || imp > 5 {
			imp = 3
		}
		keys := it.Keys
		if len(keys) == 0 {
			keys = state.ExtractMemoryKeys(text)
		}
		if len(keys) > 8 {
			keys = keys[:8]
		}
		out = append(out, state.MemoryEntry{
			Date: date, Text: text, Kind: state.NormalizeMemoryKind(it.Kind),
			Keys: keys, Importance: imp,
		})
		if len(out) >= 8 {
			break
		}
	}
	return out, true
}

// mergeMemoryEntries appends fresh notes with de-dup and correction merging
// (issue #34 acceptance: same preference said three times stays one note).
func mergeMemoryEntries(existing []state.MemoryEntry, fresh []state.MemoryEntry) []state.MemoryEntry {
	merged := append([]state.MemoryEntry(nil), existing...)
	for _, n := range fresh {
		if idx := findDuplicateNote(merged, n); idx >= 0 {
			cur := merged[idx]
			if len(n.Text) > len(cur.Text) {
				cur.Text = n.Text
			}
			seen := map[string]bool{}
			for _, k := range cur.Keys {
				seen[strings.ToLower(k)] = true
			}
			for _, k := range n.Keys {
				if k == "" || seen[strings.ToLower(k)] {
					continue
				}
				seen[strings.ToLower(k)] = true
				cur.Keys = append(cur.Keys, k)
			}
			if n.Importance > cur.Importance && !cur.Pinned {
				cur.Importance = n.Importance
			}
			if n.Kind != "" && n.Kind != "fact" && (cur.Kind == "" || cur.Kind == "fact") {
				cur.Kind = n.Kind
			}
			merged[idx] = cur
			continue
		}
		merged = append(merged, n)
	}
	return merged
}

func findDuplicateNote(existing []state.MemoryEntry, n state.MemoryEntry) int {
	norm := normalizeNoteText(n.Text)
	if norm == "" {
		return -1
	}
	nKeys := map[string]bool{}
	for _, k := range n.Keys {
		nKeys[strings.ToLower(strings.TrimSpace(k))] = true
	}
	for i, e := range existing {
		enorm := normalizeNoteText(e.Text)
		if enorm == "" {
			continue
		}
		if enorm == norm {
			return i
		}
		if len(norm) > 20 && len(enorm) > 20 && (strings.Contains(enorm, norm) || strings.Contains(norm, enorm)) {
			return i
		}
		if len(nKeys) > 0 {
			overlap := 0
			for _, k := range e.Keys {
				if nKeys[strings.ToLower(strings.TrimSpace(k))] {
					overlap++
				}
			}
			if overlap >= 2 && (strings.Contains(enorm, norm) || strings.Contains(norm, enorm) || overlap >= 3) {
				return i
			}
		}
	}
	return -1
}

func normalizeNoteText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(s)), " "))
}

func extractBracketJSON(s string) string {
	start := strings.Index(s, "[")
	end := strings.LastIndex(s, "]")
	if start < 0 || end <= start {
		return ""
	}
	return s[start : end+1]
}
