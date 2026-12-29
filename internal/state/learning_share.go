package state

import (
	"fmt"
	"path/filepath"
	"time"

	"q-agent/internal/platform"
)

type LearningShare struct {
	AttemptedAt time.Time `json:"attempted_at"`
	ExcerptHash string    `json:"excerpt_hash"`
}

func (s *Store) learningSharePath(route platform.Message) string {
	return filepath.Join(s.dir, "learning-shares", route.WorkspaceKey()+".json")
}

func (s *Store) LastLearningShare(route platform.Message) (LearningShare, error) {
	var last LearningShare
	err := read(s.learningSharePath(route), &last)
	return last, err
}

// Reserve before spending tokens. The next eligible window starts after
// all notes in this one have aged out, even on silence or a restart.
func (s *Store) ReserveLearningShare(route platform.Message, from, now time.Time, hash string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, err := s.LastLearningShare(route)
	if err != nil {
		return false, err
	}
	if last.AttemptedAt.After(from) || last.ExcerptHash == hash {
		return false, nil
	}
	if err := Atomic(s.learningSharePath(route), LearningShare{AttemptedAt: now.UTC(), ExcerptHash: hash}); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) QueueLearningShare(route platform.Message, text string, now time.Time) error {
	return s.queue(route, []string{text}, nil, fmt.Sprintf(":learning-share:%d:%d", route.ChatID, now.Unix()))
}
