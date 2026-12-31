package state

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestTranscriptRecoveryAndDeletion(t *testing.T) {
	s, m, _ := scheduleFixture(t)
	m.MessageID = 11
	key := m.WorkspaceKey()
	path := s.transcriptPath(key)
	c := Conversation{Pairs: []Pair{{User: "legacy"}, {User: "NAS", Steers: []string{"compare"}, Answer: "api_key=neverstorethis"}}}
	now := time.Now()
	save := s.atomic
	s.atomic = func(p string, v any) error {
		if err := save(p, v); err != nil {
			return err
		}
		if p == path {
			return errors.New("lost acknowledgement")
		}
		return nil
	}
	if err := s.CommitExchange(m, "update:telegram:1", c, now); err == nil {
		t.Fatal("missing failure")
	}
	s, err := Open(s.dir, nil)
	check(t, err)
	data, err := os.ReadFile(path)
	check(t, err)
	if strings.Contains(string(data), "neverstorethis") || strings.Contains(string(data), "legacy") {
		t.Fatal("unmasked or backfilled")
	}
	check(t, s.CommitExchange(m, "schedule:2", c, now))
	turns, err := s.Transcript(m)
	check(t, err)
	if len(turns) != 1 || !strings.Contains(turns[0].Text, "compare") || turns[0].MessageID != 11 {
		t.Fatal(turns)
	}
	other := m
	other.TopicID++
	other.MessageID++
	check(t, s.CommitExchange(other, "update:telegram:3", c, now))
	check(t, s.Reset(m.ConversationKey()))
	turns, err = s.Transcript(m)
	check(t, err)
	if len(turns) != 0 {
		t.Fatal("reset failed")
	}
	turns, err = s.Transcript(other)
	check(t, err)
	if len(turns) != 1 {
		t.Fatal("sibling deleted")
	}
	check(t, s.ClearMemory(key))
	s, err = Open(s.dir, nil)
	check(t, err)
	turns, err = s.Transcript(other)
	check(t, err)
	if len(turns) != 0 {
		t.Fatal("forgotten data returned")
	}
	data, err = os.ReadFile(path)
	check(t, err)
	if strings.Contains(string(data), "NAS") {
		t.Fatal("deleted text retained")
	}
}

func TestTranscriptRetention(t *testing.T) {
	s, m, _ := scheduleFixture(t)
	now := time.Now()
	key := m.WorkspaceKey()
	turns := make([]TranscriptTurn, transcriptTurns)
	for i := range turns {
		turns[i] = TranscriptTurn{At: now, MessageID: int64(i + 1), TopicID: m.TopicID}
	}
	check(t, Atomic(s.transcriptPath(key), turns))
	add := TranscriptTurn{MessageID: 999, TopicID: m.TopicID, At: now}
	got, err := s.transcriptsLocked(key, now, &add, nil)
	check(t, err)
	if len(got) != transcriptTurns || got[0].MessageID != 2 {
		t.Fatal("turn cap")
	}
	for i := range turns {
		turns[i].Text = strings.Repeat("x", 5000)
	}
	check(t, Atomic(s.transcriptPath(key), turns))
	got, err = s.transcriptsLocked(key, now, &add, nil)
	check(t, err)
	if len(got) >= transcriptTurns || encodedSize(got) > transcriptBytes {
		t.Fatal("byte cap")
	}
	got, err = s.transcriptsLocked(key, now.Add(transcriptAge+time.Second), nil, nil)
	check(t, err)
	if len(got) != 0 {
		t.Fatal("expired")
	}
}

func TestTranscriptCorruptionDuringRecovery(t *testing.T) {
	s, m, _ := scheduleFixture(t)
	m.MessageID = 7
	key := m.WorkspaceKey()
	path := s.transcriptPath(key)
	check(t, atomicBytes(path, []byte("broken")))
	save := s.atomic
	s.atomic = func(p string, v any) error {
		if p == s.path(m.ConversationKey()) {
			return errors.New("interrupted")
		}
		return save(p, v)
	}
	if err := s.CommitExchange(m, "update:telegram:7", Conversation{Pairs: []Pair{{User: "hi", Answer: "hello"}}}, time.Now()); err == nil {
		t.Fatal("missing failure")
	}
	s, err := Open(s.dir, nil)
	check(t, err)
	turns, err := s.Transcript(m)
	check(t, err)
	if len(turns) != 1 || turns[0].MessageID != 7 {
		t.Fatal("replay failed")
	}
	_, err = os.Stat(path + ".corrupt")
	check(t, err)
	check(t, s.ClearMemory(key))
	if _, err = os.Stat(path + ".corrupt"); !os.IsNotExist(err) {
		t.Fatal("quarantine retained")
	}
}
