package state

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestMemoryChangesSurviveRestartAndInvalidateSnapshots(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	route := testRoute(1, 0, 1)
	key := route.WorkspaceKey()
	now := time.Now()
	load := func() ChatMemory {
		t.Helper()
		m, err := s.LoadMemory(key)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	_, err = s.RememberPinned(key, "2020-01-01", "prefers tea", 8192)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.CommitExchange(route, "id", Conversation{Pairs: []Pair{{User: "hi", Answer: "hello"}}}, now); err != nil {
		t.Fatal(err)
	}
	before := load()
	change := MemoryChange{Action: "update", ID: before.Entries[0].ID(key), Content: "prefers coffee", Epoch: before.Epoch, Revision: before.Revision}
	if err = s.ApplyMemoryChange(key, change, 1, now, 8192); err != nil {
		t.Fatal(err)
	}
	if err = s.ApplyMemoryChange(key, change, 1, now, 8192); !errors.Is(err, ErrMemoryConflict) {
		t.Fatal(err)
	}
	if err = s.CommitDigest(key, before, before, 1, route, nil, now, 8192); !errors.Is(err, ErrStaleDigest) {
		t.Fatal(err)
	}
	s, err = Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := load()
	if len(m.Entries) != 1 || m.Entries[0].Text != change.Content || !m.Entries[0].Pinned || m.Entries[0].EffectiveImportance() != 5 || len(m.Operations) != 1 || !m.Suppresses("- PREFERS  tea.") || len(m.Pending) != 1 {
		t.Fatalf("%+v", m)
	}
	save := MemoryChange{Action: "save", Kind: "fact", Epoch: m.Epoch, Revision: m.Revision, Content: "prefers Coffee."}
	if err = s.ApplyMemoryChange(key, save, 1, now, 8192); err == nil {
		t.Fatal("duplicate accepted")
	}
	save.Content = strings.Repeat("x", 16)
	if err = s.ApplyMemoryChange(key, save, 1, now, 16); err == nil {
		t.Fatal("evicted an unrelated note")
	}
	save.Content = "prefers tea"
	if err = s.ApplyMemoryChange(key, save, 1, now, 8192); err != nil {
		t.Fatal(err)
	}
	if load().Suppresses("prefers tea") {
		t.Fatal("explicit restore still suppressed")
	}
	if _, err = s.ForgetByKeyword(key, "tea"); err != nil {
		t.Fatal(err)
	}
	if !load().Suppresses("prefers tea") {
		t.Fatal("forget did not block digest replay")
	}
	if err = s.ClearMemory(key); err != nil {
		t.Fatal(err)
	}
	if m := load(); len(m.Operations)+len(m.Suppressed)+len(m.Entries) != 0 {
		t.Fatal("clear retained metadata")
	}
}
