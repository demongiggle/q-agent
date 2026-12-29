package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"q-agent/internal/llm"
	"q-agent/internal/state"
)

func TestDigestBatchResponseContracts(t *testing.T) {
	const structured = `[{"text":"喜歡烏龍茶","kind":"preference","importance":5,"keys":["tea"]},{"text":"喜歡烏龍茶","keys":["oolong"]}]`
	const fallback = "1. [broken JSON]\n- another observation"
	chinese := state.MemoryEntry{Text: "喜歡烏龍茶", Kind: "preference", Importance: 5, Keys: []string{"tea", "oolong"}}
	for _, tc := range []struct {
		name, output string
		entry        state.MemoryEntry
		notice       string
		wantError    bool
	}{
		{"JSON duplicate", structured, chinese, " 記憶已整理，詳見 /memory。\n重點：喜歡烏龍茶", false},
		{"fenced JSON", "Here are the notes:\n```json\n" + structured + "\n```", chinese, " 記憶已整理，詳見 /memory。\n重點：喜歡烏龍茶", false},
		{"malformed with list", fallback, state.MemoryEntry{Text: fallback, Kind: "fact", Importance: 3, Keys: []string{"broken", "json", "another", "observation"}}, " memory digested, see /memory for full notes.\nHighlight: [broken JSON]", false},
		{"empty array", "[]", state.MemoryEntry{}, "", false},
		{"blank", " \n", state.MemoryEntry{}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, _ := digestFixture(t)
			owner := input(1, -10, 7, 1, "")
			key := owner.WorkspaceKey()
			at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			conv := state.Conversation{Pairs: []state.Pair{{User: "remember tea", Steers: []string{"oolong"}, Answer: "saved"}}}
			must(t, r.Store.CommitExchange(owner, "tea-1", conv, at))
			p := &memoryProvider{complete: func(context.Context, llm.Request, int) (string, error) { return tc.output, nil }}
			installMemoryProvider(r, p)
			err := r.digestChat(context.Background(), key, state.ChatRecord{Platform: owner.Platform, ChatID: owner.ChatID, Owner: owner.UserID})
			if tc.wantError {
				if err == nil || err.Error() != "empty digest summary" {
					t.Fatalf("digest error %v", err)
				}
			} else {
				must(t, err)
			}
			const system = "Distill a day of chat history into durable long-term memory notes. Keep only lasting facts: user preferences, decisions made, project context with names and versions, and lessons from failures. Merge duplicates, update corrected preferences instead of adding a second note, drop one-off tool output and small talk. Never repeat secrets, tokens, or credentials. Reply in the same language the user uses most in the transcript. Reply with strict JSON only: an array of 0-8 objects like [{\"text\":\"...\",\"kind\":\"preference|project|decision|lesson|fact\",\"keys\":[\"keyword1\",\"keyword2\"],\"importance\":1-5}], no preamble, no code fences. importance 5 = lasting preference/identity, 1 = trivia."
			want := []llm.Message{{Role: "system", Content: system}, {Role: "user", Content: "Source 1 (tea-1), topic 7, 2026-01-02T03:04:05Z:\nuser: remember tea\nsteer: oolong\nassistant: saved\n\n"}}
			if len(p.requests) != 1 || !reflect.DeepEqual(p.requests[0].Messages, want) || len(p.requests[0].Tools) != 0 || p.requests[0].Temperature != 0.2 {
				t.Fatalf("provider requests %+v", p.requests)
			}
			reopened, err := state.Open(r.Config.StateDir, nil)
			must(t, err)
			mem, err := reopened.LoadMemory(key)
			must(t, err)
			if tc.wantError {
				if mem.Cursor != 0 || len(mem.Pending) != 1 || mem.Pending[0].ID != "tea-1" {
					t.Fatalf("pending %+v", mem)
				}
			} else if mem.Cursor != 1 || len(mem.Pending) != 0 || mem.Retry.Work || mem.Retry.Attempts != 0 {
				t.Fatalf("ack %+v", mem)
			}
			if tc.notice == "" {
				if len(mem.Entries) != 0 || len(mem.Notices) != 0 {
					t.Fatalf("unexpected output %+v", mem)
				}
				return
			}
			if len(mem.Entries) != 1 || len(mem.Notices) != 1 {
				t.Fatalf("entries or notices %+v", mem)
			}
			expected := tc.entry
			expected.Date = mem.Entries[0].Date
			_, err = time.Parse("2006-01-02", expected.Date)
			must(t, err)
			if !reflect.DeepEqual(mem.Entries[0], expected) || !slices.Equal(mem.Notices[0].Parts, []string{expected.Date + tc.notice}) {
				t.Fatalf("entry %+v notice %+v", mem.Entries, mem.Notices)
			}
		})
	}
}

func TestCompactionFallbackAndCaps(t *testing.T) {
	r, _, _ := digestFixture(t)
	const date = "2026-01-02"
	newest := state.MemoryEntry{Date: date, Text: "new note"}
	mem := state.ChatMemory{Entries: []state.MemoryEntry{{Date: "2026-01-01", Kind: "fact", Text: "old note"}, newest}}
	var lines, objects []string
	for i := 1; i <= 9; i++ {
		lines = append(lines, fmt.Sprintf("%d) item%d", i, i))
		objects = append(objects, fmt.Sprintf(`{"text":"item%d","kind":"unknown","importance":10,"keys":["1","2","3","4","5","6","7","8","9"]}`, i))
	}
	for _, tc := range []struct {
		name, raw    string
		explicitKeys bool
	}{
		{"list", strings.Join(lines, "\n"), false}, {"JSON", "[" + strings.Join(objects, ",") + "]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &memoryProvider{complete: func(context.Context, llm.Request, int) (string, error) { return tc.raw, nil }}
			got, changed, err := r.compactMemory(context.Background(), p, "model", "low", mem, date)
			must(t, err)
			wantRequest := []llm.Message{{Role: "system", Content: "Compress these older long-term memory notes into fewer lines, preserving every durable fact (preferences, decisions, project context, names). Never repeat secrets. Reply with short bullet lines using - markers, plain text, no preamble."}, {Role: "user", Content: "- [2026-01-01|fact] old note\n"}}
			if len(p.requests) != 1 || !reflect.DeepEqual(p.requests[0].Messages, wantRequest) {
				t.Fatalf("requests %+v", p.requests)
			}
			var want []state.MemoryEntry
			for i := 1; i <= 8; i++ {
				text := fmt.Sprintf("item%d", i)
				keys := []string{text}
				if tc.explicitKeys {
					keys = strings.Fields("1 2 3 4 5 6 7 8")
				}
				want = append(want, state.MemoryEntry{Date: date, Text: text, Kind: "fact", Keys: keys, Importance: 3})
			}
			want = append(want, newest)
			if !changed || !reflect.DeepEqual(got.Entries, want) {
				t.Fatalf("compacted %v entries %+v", changed, got.Entries)
			}
		})
	}
}

func TestMemoryHistoryLedgerAndReadFailures(t *testing.T) {
	r, _, _ := digestFixture(t)
	owner := input(1, -10, 7, 1, "")
	key := owner.WorkspaceKey()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	sched, err := r.Store.CreateSchedule(state.Schedule{Route: owner, Kind: "agent", Text: "check tea", Repeat: "daily", Timezone: "UTC", At: at}, at.Add(-time.Hour))
	must(t, err)
	_, err = r.Store.AppendMemory(key, "2026-01-01", "oolong茶", 8192)
	must(t, err)
	conv := state.Conversation{Pairs: []state.Pair{{User: "tea", Answer: "yes"}}}
	must(t, r.Store.CommitExchange(owner, "tea-1", conv, at))
	ledger := llm.Message{Role: "system", Content: "Live schedules in this topic (1):\n- " + sched.ID + " | agent daily | next 2026-01-02T03:04:05Z | check tea"}
	const heading = "Long-term memory for this chat (distilled nightly, newest last):\n- [2026-01-01] "
	memory := llm.Message{Role: "system", Content: heading + "oolong茶\nUnconsolidated notes (not yet digested, may contain noise):\n- [pending 2026-01-02T03:04:05Z] user: tea assistant: yes"}
	checkHistory := func(limit int, prefix ...llm.Message) {
		t.Helper()
		want := append(prefix, llm.Message{Role: "user", Content: "tea"}, llm.Message{Role: "assistant", Content: "yes"})
		if got := r.memoryHistoryWithin(owner, conv, "oolong", limit); !reflect.DeepEqual(got, want) {
			t.Fatalf("limit %d: got %#v want %#v", limit, got, want)
		}
	}
	checkHistory(2000, ledger, memory)
	checkHistory(len(heading+"oolong")+2, ledger, llm.Message{Role: "system", Content: heading + "oolong"})
	r.Config.Memory.Enabled = false
	checkHistory(2000, ledger)
	r.Config.Memory.Enabled = true
	must(t, os.WriteFile(filepath.Join(r.Config.StateDir, "memory", key+".json"), []byte("{"), 0600))
	checkHistory(2000)
}

func TestMemoryRenderingBoundaries(t *testing.T) {
	mem := state.ChatMemory{Entries: []state.MemoryEntry{{Date: "old", Text: "first"}, {Date: "new", Text: "茶xyz"}}}
	const head = "Notes\n"
	for _, tc := range []struct {
		limit int
		want  string
	}{
		{len(head), ""}, {len(head+"- [new] ") + 2, ""}, {len(head + "- [new] 茶"), head + "- [new] 茶"}, {200, head + "- [old] first\n- [new] 茶xyz"},
	} {
		if got := renderMemoryText(mem, tc.limit, head); got != tc.want {
			t.Errorf("legacy render(%d)=%q, want %q", tc.limit, got, tc.want)
		}
	}
	const ledger = "abc茶xyz"
	const suffix = "\n… (truncated; use schedule_list for full list)"
	for _, tc := range []struct {
		limit int
		want  string
	}{{0, ledger}, {4, "abc" + suffix}, {6, "abc茶" + suffix}, {len(ledger), ledger}} {
		if got := truncateLedgerBlock(ledger, tc.limit); got != tc.want {
			t.Errorf("ledger(%d)=%q want %q", tc.limit, got, tc.want)
		}
	}
}

func TestMemoryContextSkipsExpiredPinsAndPrioritizesLatestCorrection(t *testing.T) {
	r, _, _ := digestFixture(t)
	m := input(1, -10, 7, 1, "想問一下我之前最喜歡喝的是什麼茶，烏龍還是紅茶？")
	expired := time.Now().Add(-time.Hour)
	mem := state.ChatMemory{Version: state.MemoryVersion, Entries: []state.MemoryEntry{
		{Text: "obsolete pin", Pinned: true, ExpiresAt: &expired},
		{Text: "喜歡烏龍茶", Keys: []string{"烏龍"}},
	}}
	must(t, state.Atomic(filepath.Join(r.Config.StateDir, "memory", m.WorkspaceKey()+".json"), mem))
	h := r.memoryHistoryWithQuery(m, state.Conversation{}, m.Text)
	if len(h) == 0 || strings.Contains(h[0].Content, "obsolete") || !strings.Contains(h[0].Content, "烏龍") {
		t.Fatal(h)
	}
	if !queryTokens(m.Text)["烏龍"] {
		t.Fatal("missing Chinese query term")
	}
	text := renderPendingText([]state.SourceEvent{{At: expired, Transcript: strings.Repeat("old", 100)}, {At: time.Now(), Transcript: "correction"}}, 120, pendingMemoryHeading)
	if !strings.Contains(text, "correction") {
		t.Fatal(text)
	}
}
