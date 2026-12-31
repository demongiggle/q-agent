package state

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ID is the chat-local content identifier used by memory_search.
func (e MemoryEntry) ID(key string) string {
	hash := sha256.Sum256([]byte(key + "\x00" + e.Date + "\x00" + e.Text))
	return fmt.Sprintf("mem_%x", hash[:10])
}

type MemoryChange struct {
	Action, ID, Content, Kind string
	Epoch, Revision           uint64
}

type MemoryOperation struct {
	At     time.Time `json:"at"`
	Action string    `json:"action"`
	Actor  int64     `json:"actor"`
	Before string    `json:"before,omitempty"`
	After  string    `json:"after,omitempty"`
}

var ErrMemoryConflict = errors.New("memory changed or target is ambiguous, search again")

// A bounded list of fingerprints suppresses replays without saving deleted
// text. Ignore differences in case, whitespace and common bullet formatting.
func noteFingerprint(text string) string {
	normalized := strings.ToLower(strings.Join(strings.Fields(text), " "))
	normalized = strings.TrimRight(strings.TrimLeft(normalized, "-*• "), "。.!！ ")
	hash := sha256.Sum256([]byte(normalized))
	return fmt.Sprintf("%x", hash[:16])
}

func (m *ChatMemory) suppressNote(text string) {
	hash := noteFingerprint(text)
	m.Suppressed = slices.DeleteFunc(m.Suppressed, func(h string) bool { return h == hash })
	m.Suppressed = append(m.Suppressed, hash)
	if len(m.Suppressed) > 256 {
		m.Suppressed = m.Suppressed[len(m.Suppressed)-256:]
	}
}

func (m *ChatMemory) restoreNote(text string) {
	hash := noteFingerprint(text)
	m.Suppressed = slices.DeleteFunc(m.Suppressed, func(h string) bool { return h == hash })
}

func (m ChatMemory) Suppresses(text string) bool {
	if len(m.Suppressed) == 0 {
		return false
	}
	if slices.Contains(m.Suppressed, noteFingerprint(text)) {
		return true
	}
	for _, line := range strings.Split(text, "\n") {
		if slices.Contains(m.Suppressed, noteFingerprint(line)) {
			return true
		}
	}
	return false
}

// ValidateMemoryChange is shared by the preview and the locked commit.
// Never guess which entry to edit, or evict an unrelated note to make room.
func (m ChatMemory) ValidateMemoryChange(key string, c MemoryChange, now time.Time, maxBytes int) (int, error) {
	if c.Epoch != m.Epoch || c.Revision != m.Revision {
		return -1, ErrMemoryConflict
	}
	idx := -1
	switch c.Action {
	case "save":
		if c.ID != "" || NormalizeMemoryKind(c.Kind) != c.Kind {
			return -1, errors.New("invalid save")
		}
	case "update", "delete":
		for i, e := range m.Entries {
			if e.ID(key) == c.ID {
				if idx >= 0 || e.Expired(now) {
					return -1, ErrMemoryConflict
				}
				idx = i
			}
		}
		if idx < 0 {
			return -1, ErrMemoryConflict
		}
		if c.Action == "delete" {
			return idx, nil
		}
	default:
		return -1, errors.New("invalid memory action")
	}
	if strings.TrimSpace(c.Content) == "" || len(c.Content) > 2000 {
		return -1, errors.New("expected 1-2000 bytes of note text")
	}
	size := m.Bytes() + len(c.Content)
	if idx >= 0 {
		size -= len(m.Entries[idx].Text)
	}
	if size > maxBytes {
		return -1, errors.New("memory full, no notes displaced")
	}
	hash := noteFingerprint(c.Content)
	for _, e := range m.Entries {
		if !e.Expired(now) && noteFingerprint(e.Text) == hash {
			return -1, errors.New("note already exists")
		}
	}
	return idx, nil
}

func (s *Store) ApplyMemoryChange(key string, c MemoryChange, actor int64, now time.Time, maxBytes int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.loadMemory(key)
	if err != nil {
		return err
	}
	idx, err := m.ValidateMemoryChange(key, c, now, maxBytes)
	if err != nil {
		return err
	}
	// Detach mutable slices from the recovery cache until the write commits.
	m.Entries = slices.Clone(m.Entries)
	m.Suppressed = slices.Clone(m.Suppressed)
	op := MemoryOperation{At: now.UTC(), Actor: actor, Action: c.Action, Before: c.ID}
	e := MemoryEntry{Kind: c.Kind, Importance: 3}
	if idx >= 0 {
		e = m.Entries[idx]
		m.suppressNote(e.Text)
		m.Entries = slices.Delete(m.Entries, idx, idx+1)
	}
	if c.Action != "delete" {
		if s.policy.ContainsSecret(c.Content) {
			return errors.New("sensitive note rejected")
		}
		e.Text = c.Content
		e.Date = now.Format(time.DateOnly)
		e.Keys = ExtractMemoryKeys(e.Text)
		m.restoreNote(e.Text)
		m.Entries = append(m.Entries, e)
		op.After = e.ID(key)
	}
	m.Operations = append(m.Operations, op)
	if len(m.Operations) > 64 {
		m.Operations = m.Operations[len(m.Operations)-64:]
	}
	m.Revision++
	return s.writeMemory(key, m)
}
