package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"q-agent/internal/llm"
	"q-agent/internal/localtools"
	"q-agent/internal/state"
)

func TestConversationTools(t *testing.T) {
	r, _, _ := fixture(t)
	r.Config.Memory.Timezone = "Asia/Taipei"
	m := input(1, -10, 7, 1, "")
	tools := &memoryTools{scheduleTools: &scheduleTools{base: noTools{}, runtime: r, owner: m}, interactive: true}
	ctx := t.Context()
	now := time.Now().UTC().AddDate(0, 0, -2)
	at := time.Date(now.Year(), now.Month(), now.Day(), 17, 0, 0, 0, time.UTC)
	for i := 1; i <= 9; i++ {
		route := m
		route.MessageID = int64(i)
		text := "NAS 儲存"
		switch i {
		case 3:
			text += strings.Repeat("界", 3500) + "終點"
		case 8:
			route.TopicID++
			text = "foreign"
		case 9:
			route.ChatID = -20
			text = "foreign"
		}
		must(t, r.Store.CommitExchange(route, fmt.Sprintf("update:telegram:%d", i), state.Conversation{Pairs: []state.Pair{{User: text, Answer: "api_key=secretvalue"}}}, at))
	}
	run := func(name, raw string) conversationPage {
		t.Helper()
		out, err := tools.Execute(ctx, discoveryCall(name, raw))
		must(t, err)
		if len(out) > localtools.OutputLimit || strings.Contains(out, "foreign") || strings.Contains(out, "secretvalue") {
			t.Fatal("unsafe result")
		}
		var page conversationPage
		must(t, json.Unmarshal([]byte(out), &page))
		return page
	}
	day := at.Add(8 * time.Hour).Format(time.DateOnly)
	page := run("conversation_search", fmt.Sprintf(`{"query":"nas 儲存","from":"%s","to":"%s"}`, day, day))
	if len(page.Turns) != 5 || page.Next == nil || *page.Next != 5 || page.Turns[0].MessageID != 7 {
		t.Fatal("search")
	}
	if len(run("conversation_list", `{"offset":5}`).Turns) != 2 {
		t.Fatal("paging")
	}
	if len(run("conversation_list", fmt.Sprintf(`{"to":"%s"}`, at.Format(time.DateOnly))).Turns) != 0 {
		t.Fatal("timezone")
	}
	page = run("conversation_read", `{"message_id":3,"context":2}`)
	if len(page.Turns) != 5 || page.Next == nil {
		t.Fatal("context")
	}
	var text string
	for page.Next != nil {
		text += page.Turns[len(page.Turns)/2].Text
		page = run("conversation_read", fmt.Sprintf(`{"message_id":3,"offset":%d}`, *page.Next))
	}
	if !strings.Contains(text+page.Turns[0].Text, strings.Repeat("界", 3500)+"終點") {
		t.Fatal("lost continuation")
	}
	deny := func(name, raw string) {
		t.Helper()
		if _, err := tools.Execute(ctx, discoveryCall(name, raw)); err == nil {
			t.Fatal(name, raw)
		}
	}
	for _, raw := range []string{`{"message_id":8}`, `{"message_id":9}`, `{"message_id":1,"topic_id":8}`, `{"message_id":1,"context":3}`} {
		deny("conversation_read", raw)
	}
	deny("conversation_search", `{"query":" "}`)
	deny("conversation_list", `{"from":"2026-02-30"}`)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := tools.Execute(cancelled, discoveryCall("conversation_list", "{}")); err != context.Canceled {
		t.Fatal(err)
	}
	for i := range 3 {
		tools.interactive = i != 0
		r.Config.Memory.Enabled = i != 1
		if i == 2 {
			tools.owner.ChatID = -999
		}
		for _, name := range conversationNames {
			if hasTool(tools.Schemas(), name) {
				t.Fatal("exposed", name)
			}
			deny(name, "{}")
		}
	}
}

func TestConversationDiscoveryRoundTrip(t *testing.T) {
	r, _, _ := fixture(t)
	r.Config.Limits.ToolDiscovery = "always"
	p := &learningToolProvider{replies: []llm.Message{
		{Content: "NAS DS224+"},
		{ToolCalls: []llm.ToolCall{{ID: "lookup", Name: toolSearchName, Arguments: json.RawMessage(`{"query":"conversation_search"}`)}}},
		{ToolCalls: []llm.ToolCall{{ID: "find", Name: toolInvokeName, Arguments: json.RawMessage(`{"name":"conversation_search","arguments":{"query":"NAS"}}`)}}},
		{Content: "DS224+"},
	}}
	r.Providers = func(state.Conversation) (llm.Provider, error) { return p, nil }
	send := func(id int64, text string) {
		m := input(id, 1, 0, 1, text)
		m.MessageID = 100 + id
		must(t, r.Handle(t.Context(), m))
		r.Wait()
	}
	send(1, "請推薦 NAS")
	send(2, "之前推薦了什麼？")
	if len(p.requests) != 4 || hasTool(p.requests[1].Tools, "conversation_search") {
		t.Fatal("unexpected discovery flow", len(p.requests))
	}
	found := false
	for _, msg := range p.requests[3].Messages {
		if msg.Role == "tool" && msg.ToolCallID == "find" && msg.Untrusted && strings.Contains(msg.Content, "DS224+") && strings.Contains(msg.Content, "101") {
			found = true
		}
	}
	if !found {
		t.Fatal("missing untrusted anchored transcript")
	}
	send(3, "/new")
	turns, err := r.Store.Transcript(input(4, 1, 0, 1, ""))
	must(t, err)
	if len(turns) != 0 {
		t.Fatal("history survived /new")
	}
}
