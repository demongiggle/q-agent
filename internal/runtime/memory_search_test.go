package runtime

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"q-agent/internal/llm"
	"q-agent/internal/redaction"
	"q-agent/internal/state"
)

func TestMemorySearchInteractive(t *testing.T) {
	r, _, _ := fixture(t)
	dm := input(1, 1, 0, 1, "我上次去日本住哪間飯店？")
	_, err := r.Store.AppendMemory(dm.WorkspaceKey(), "2020-01-02", "京都的青松飯店", 8192)
	must(t, err)
	_, err = r.Store.AppendMemory(input(2, -10, 7, 1, "").WorkspaceKey(), "2020-01-02", "其他群組的飯店", 8192)
	must(t, err)
	p := &learningToolProvider{replies: []llm.Message{
		{ToolCalls: []llm.ToolCall{{ID: "m1", Name: memorySearchName, Arguments: json.RawMessage(`{"query":"日本 飯店","historical":true}`)}}},
		{Content: "青松飯店"},
	}}
	r.Providers = func(state.Conversation) (llm.Provider, error) { return p, nil }
	must(t, r.Handle(context.Background(), dm))
	r.Wait()
	if len(p.requests) != 2 || !hasTool(p.requests[0].Tools, memorySearchName) || !hasTool(p.requests[0].Tools, scheduleListName) {
		t.Fatalf("unexpected model steps: %+v", p.requests)
	}
	for _, m := range p.requests[0].Messages {
		if strings.Contains(m.Content, "青松") {
			t.Fatal("old memory injected before search")
		}
	}
	for _, m := range p.requests[1].Messages {
		if m.Role != "tool" || m.Name != memorySearchName {
			continue
		}
		if !m.Untrusted || !strings.Contains(m.Content, "青松") || !strings.Contains(m.Content, "2020-01-02") || strings.Contains(m.Content, "其他群組") {
			t.Fatalf("result: %+v", m)
		}
		return
	}
	t.Fatal("missing tool result")
}

func TestMemorySearchPolicyAndLimits(t *testing.T) {
	r, _, _ := fixture(t)
	m := input(1, 1, 0, 1, "")
	tool := &memoryTools{scheduleTools: &scheduleTools{base: noTools{}, runtime: r, owner: m}, interactive: true}
	call := func(raw string) (string, error) {
		return tool.Execute(context.Background(), llm.ToolCall{Name: memorySearchName, Arguments: json.RawMessage(raw)})
	}
	const query = `{"query":"京都"}`
	deny := func() {
		t.Helper()
		if hasTool(tool.Schemas(), memorySearchName) {
			t.Fatal("advertised to ineligible caller")
		}
		if _, err := call(query); err == nil {
			t.Fatal("unauthorized call accepted")
		}
	}
	tool.interactive = false
	deny()
	tool.interactive = true
	r.Config.Memory.Enabled = false
	deny()
	r.Config.Memory.Enabled = true
	tool.owner.UserID = 2
	deny()
	tool.owner = m
	for _, raw := range []string{`{}`, `{"query":" "}`, `{"query":"京都","chat_id":2}`, `{"query":"京都","limit":6}`, `{"query":"京都","days":0}`, `{"query":"京都","limit":0}`} {
		if _, err := call(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	policy, err := redaction.New(redaction.Config{}, []string{"hidden-value"})
	must(t, err)
	r.Options.Redaction = policy
	for _, v := range []string{"一", "二", "三", "四", "五", "六"} {
		_, err = r.Store.AppendMemory(m.WorkspaceKey(), "2020-04-01", "京都 hidden-value "+v, 8192)
		must(t, err)
	}
	got, err := call(query)
	must(t, err)
	var hits []struct{ ID, Date, Kind, Text string }
	must(t, json.Unmarshal([]byte(got), &hits))
	if len(hits) != 5 || hits[0].ID == "" || hits[0].Kind != "fact" || strings.Contains(got, "hidden-value") {
		t.Fatalf("hits: %s", got)
	}
	again, err := call(`{"query":"京都","limit":1}`)
	must(t, err)
	if !strings.Contains(again, hits[0].ID) || strings.Count(again, "mem_") != 1 {
		t.Fatal(again)
	}
	for _, raw := range []string{`{"query":"京都","days":7}`, `{"query":"大阪"}`} {
		got, err = call(raw)
		must(t, err)
		if got != "[]" {
			t.Fatal(got)
		}
	}
	r.Config.Memory.MaxContextBytes = 150
	got, err = call(query)
	must(t, err)
	if len(got) > 150 || !json.Valid([]byte(got)) {
		t.Fatal(got)
	}
}

func TestMemorySearchRanking(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	notes := []state.MemoryEntry{
		{Date: "2026-12-01", Text: "team meeting", Pinned: true, Importance: 5},
		{Date: "2026-12-01", Text: "tea order", Importance: 1},
		{Date: "2020-01-01", Text: "old café", Keys: []string{"Tea"}, Importance: 5},
		{Date: "2020-01-01", Text: "old café", Keys: []string{"Tea"}, Importance: 5},
	}
	for _, historical := range []bool{false, true} {
		got := searchMemoryEntries(notes, queryTokens("tea"), now, "", historical)
		if len(got) != 2 || (got[0].Text == "old café") != historical {
			t.Fatalf("historical=%v results=%+v", historical, got)
		}
	}
}

func TestMemorySelectiveContext(t *testing.T) {
	r, _, _ := fixture(t)
	m := input(1, 1, 0, 1, "")
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	expired := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	mem := state.ChatMemory{Version: state.MemoryVersion, Epoch: 1, Entries: []state.MemoryEntry{
		{Date: "2020-01-01", Kind: "preference", Text: "brief answers"},
		{Date: "2020-01-01", Kind: "preference", Text: "expired tea", ExpiresAt: &expired},
		{Date: "2026-11-24", Text: "past tea"},
		{Date: "2026-11-25", Text: "fresh tea"},
		{Date: "2026-12-01", Text: "unrelated", Importance: 5},
	}, Pending: []state.SourceEvent{{At: now.Add(-24 * time.Hour), Transcript: "stale journal"}}}
	must(t, state.Atomic(filepath.Join(r.Config.StateDir, "memory", m.WorkspaceKey()+".json"), mem))
	history := r.memoryHistoryAt(m, state.Conversation{}, "tea", 2000, now)
	if len(history) != 1 || !strings.Contains(history[0].Content, "fresh tea") || !strings.Contains(history[0].Content, "brief answers") {
		t.Fatalf("history: %+v", history)
	}
	for _, bad := range []string{"past tea", "expired", "unrelated", "stale journal"} {
		if strings.Contains(history[0].Content, bad) {
			t.Fatalf("%s in %s", bad, history[0].Content)
		}
	}
	tool := &memoryTools{scheduleTools: &scheduleTools{base: noTools{}, runtime: r, owner: m}, interactive: true}
	result, err := tool.Execute(context.Background(), llm.ToolCall{Name: memorySearchName, Arguments: json.RawMessage(`{"query":"tea"}`)})
	must(t, err)
	if strings.Contains(result, "expired") {
		t.Fatal(result)
	}
	chat := state.ChatRecordWithKey{Key: m.WorkspaceKey()}
	if text, ok := r.buildProactiveInput(chat); ok || strings.Contains(text, "past tea") || strings.Contains(text, "fresh tea") {
		t.Fatalf("companion used events or triggered on preferences: %s", text)
	}
	must(t, r.Store.Save(m.ConversationKey(), state.Conversation{Pairs: []state.Pair{{User: "hello", Answer: "hi"}}}))
	text, ok := r.buildProactiveInput(chat)
	if !ok || !strings.Contains(text, "brief answers") || strings.Contains(text, "tea") || strings.Contains(text, "unrelated") {
		t.Fatalf("unexpected companion context %s", text)
	}
}
