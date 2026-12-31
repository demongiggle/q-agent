package state

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"q-agent/internal/platform"
)

const (
	transcriptTurns = 512
	transcriptBytes = 2 << 20
	transcriptAge   = 90 * 24 * time.Hour
)

// TranscriptTurn anchors an exchange to its initiating Telegram message.
// The timestamp is the commit time, not a fabricated Telegram send time.
type TranscriptTurn struct {
	MessageID int64     `json:"message_id"`
	TopicID   int64     `json:"topic_id"`
	At        time.Time `json:"completed_at"`
	Text      string    `json:"text"`
	Truncated bool      `json:"truncated,omitempty"`
}

func (s *Store) transcriptPath(key string) string {
	return filepath.Join(s.dir, "transcripts", platform.WorkspaceKey(key, 0)+".json")
}

func (s *Store) newTranscript(m platform.Message, source string, p Pair, at time.Time) *TranscriptTurn {
	if m.Platform != "telegram" || m.ChatID == 0 || m.MessageID <= 0 || p.Interrupted || !interactiveSource(m, source) {
		return nil
	}
	text := s.policy.Redact(sourceTranscript(p))
	prefix := UTF8Prefix(text, 16<<10)
	return &TranscriptTurn{MessageID: m.MessageID, TopicID: m.TopicID, At: at, Text: prefix, Truncated: len(prefix) < len(text)}
}

// No secondary index. Append and prune in the same atomic replacement.
// Recovery can replay an intent after the file rename.
func (s *Store) transcriptsLocked(key string, now time.Time, add *TranscriptTurn, drop *int64) ([]TranscriptTurn, error) {
	path := s.transcriptPath(key)
	var turns []TranscriptTurn
	if err := read(path, &turns); err != nil {
		// Never treat a filesystem error as corruption. On journal replay
		// isolate a malformed file instead of blocking every chat at startup.
		var ioErr *os.PathError
		if add == nil || errors.As(err, &ioErr) {
			return nil, err
		}
		if err := os.Rename(path, path+".corrupt"); err != nil {
			return nil, err
		}
		turns = nil
	}
	before := len(turns)
	cutoff := now.Add(-transcriptAge)
	turns = slices.DeleteFunc(turns, func(v TranscriptTurn) bool {
		return v.At.Before(cutoff) || drop != nil && v.TopicID == *drop || add != nil && v.TopicID == add.TopicID && v.MessageID == add.MessageID
	})
	if add != nil && !add.At.Before(cutoff) {
		turns = append(turns, *add)
	}
	if add == nil && len(turns) == before {
		return turns, nil
	}
	size := 2
	for i := len(turns) - 1; i >= 0; i-- {
		size += encodedSize(turns[i]) + 1
		if size > transcriptBytes || len(turns)-i > transcriptTurns {
			turns = turns[i+1:]
			break
		}
	}
	return turns, s.atomic(path, turns)
}

func (s *Store) resetTranscriptLocked(conversation string) error {
	key, suffix, ok := strings.Cut(conversation, ":")
	if !ok {
		return nil
	}
	topic, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil {
		return nil
	}
	_, err = s.transcriptsLocked(key, time.Now(), nil, &topic)
	return err
}

// Transcript returns only this topic, oldest first. Never expose an
// unfiltered chat snapshot to the caller.
func (s *Store) Transcript(m platform.Message) ([]TranscriptTurn, error) {
	if m.Platform != "telegram" || m.ChatID == 0 {
		return nil, errors.New("invalid conversation")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	turns, err := s.transcriptsLocked(m.WorkspaceKey(), time.Now(), nil, nil)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(turns, func(v TranscriptTurn) bool { return v.TopicID != m.TopicID }), nil
}
