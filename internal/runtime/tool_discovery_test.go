package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"q-agent/internal/config"
	"q-agent/internal/mcpclient"

	"q-agent/internal/llm"
	"q-agent/internal/localtools"
	"q-agent/internal/redaction"
	"q-agent/internal/state"
)

type discoveryBase struct {
	tools []llm.Tool
	calls []llm.ToolCall
}

func (b *discoveryBase) Schemas() []llm.Tool { return b.tools }
func (b *discoveryBase) Execute(_ context.Context, call llm.ToolCall) (string, error) {
	b.calls = append(b.calls, call)
	return "remote answer", nil
}

func discoveryCall(name, raw string) llm.ToolCall {
	return llm.ToolCall{Name: name, ID: "call1", Arguments: json.RawMessage(raw)}
}

func TestDiscoveryDispatch(t *testing.T) {
	r, _, _ := fixture(t)
	base := &discoveryBase{tools: []llm.Tool{
		{Name: "read"}, {Name: "docs__lookup", Description: "Look up articles", Parameters: object(map[string]any{"key": map[string]any{"type": "string"}}, "key")},
		{Name: "docs__other"}, {Name: "extra", Description: strings.Repeat("a", localtools.OutputLimit)},
	}}
	fresh := func() *discoveryTools {
		return &discoveryTools{learningTools: &learningTools{base: base, runtime: r, owner: input(1, 1, 0, 1, "")}}
	}
	d := fresh()
	ctx := t.Context()
	initial := d.Schemas()
	if !hasTool(initial, "read") || !hasTool(initial, "extra") || !hasTool(initial, toolSearchName) || !hasTool(initial, toolInvokeName) || hasTool(initial, "docs__lookup") {
		t.Fatal("wrong native list")
	}
	search := discoveryCall(toolSearchName, `{"query":"articles"}`)
	invoke := discoveryCall(toolInvokeName, `{"name":"docs__lookup","arguments":{"key":"x"}}`)
	deny := func(tool *discoveryTools, call llm.ToolCall) {
		t.Helper()
		before := len(base.calls)
		if _, err := tool.Execute(ctx, call); err == nil || len(base.calls) != before {
			t.Fatalf("should have denied %s %s", call.Name, call.Arguments)
		}
	}
	deny(d, invoke)
	deny(d, discoveryCall("docs__lookup", "{}"))
	deny(d, discoveryCall(toolSearchName, `{"query":"   "}`))
	deny(d, discoveryCall(toolSearchName, `{"query":"docs","chat_id":2}`))
	if got, err := d.Execute(ctx, discoveryCall(toolSearchName, `{"query":"missing"}`)); err != nil || got != "[]" {
		t.Fatalf("%s %v", got, err)
	}
	got, err := d.Execute(ctx, search)
	must(t, err)
	var hits []llm.Tool
	must(t, json.Unmarshal([]byte(got), &hits))
	if len(hits) != 1 || hits[0].Name != "docs__lookup" || hits[0].Parameters["properties"] == nil {
		t.Fatal(got)
	}
	deny(d, invoke) // No same-batch grant.
	if !reflect.DeepEqual(initial, d.Schemas()) {
		t.Fatal("changed wire schemas")
	}
	deny(fresh(), invoke)
	deny(d, discoveryCall(toolInvokeName, `{"name":"docs__lookup","arguments":null}`))
	deny(d, discoveryCall(toolInvokeName, `{"name":"tool_search","arguments":{}}`))
	deny(d, discoveryCall(toolInvokeName, `{"name":"docs__other","arguments":{}}`))
	got, err = d.Execute(ctx, invoke)
	must(t, err)
	if got != "remote answer" || len(base.calls) != 1 || base.calls[0].Name != "docs__lookup" || string(base.calls[0].Arguments) != `{"key":"x"}` || base.calls[0].ID != invoke.ID {
		t.Fatal(base.calls)
	}
	base.tools[1].Description = "changed"
	deny(d, invoke)
	d.Schemas()
	base.tools[1].Description = "Look up articles"
	deny(d, invoke)
	_, err = d.Execute(ctx, search)
	must(t, err)
	d.Schemas()
	r.Config.Telegram.AllowedUsers = nil
	deny(d, invoke)
	deny(d, search)
	if len(d.Schemas()) != 0 {
		t.Fatal("unauthorized tools exposed")
	}
	r.Config.Telegram.AllowedUsers = []int64{1}
	d.recalled = true
	deny(d, invoke)
	deny(d, search)
	deny(d, discoveryCall("read", "{}"))
	if len(d.Schemas()) != 0 {
		t.Fatal("research lock bypassed")
	}
}

func TestDiscoveryBoundedResults(t *testing.T) {
	r, _, _ := fixture(t)
	base := &discoveryBase{}
	for _, name := range []string{"docs__z", "docs__b", "docs__a", "docs__d", "docs__c", "docs__x", "docs__x"} {
		base.tools = append(base.tools, llm.Tool{Name: name, Description: strings.Repeat("x", 3000)})
	}
	d := &discoveryTools{learningTools: &learningTools{base: base, runtime: r, owner: input(1, 1, 0, 1, "")}}
	for query, want := range map[string]string{"docs": "docs__a,docs__b", "docs__z": "docs__z", "docs__x": ""} {
		result, err := d.Execute(t.Context(), discoveryCall(toolSearchName, `{"query":"`+query+`"}`))
		must(t, err)
		var tools []llm.Tool
		must(t, json.Unmarshal([]byte(result), &tools))
		var names []string
		for _, tool := range tools {
			names = append(names, tool.Name)
		}
		if len(result) > localtools.OutputLimit || strings.Join(names, ",") != want {
			t.Fatal(names)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := d.Execute(ctx, discoveryCall(toolSearchName, "{}")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestDiscoveryRuntimeModes(t *testing.T) {
	r, _, _ := fixture(t)
	p := &learningToolProvider{replies: []llm.Message{
		{Content: "ok"},
		{ToolCalls: []llm.ToolCall{discoveryCall(toolSearchName, `{"query":"schedule_list"}`)}},
		{ToolCalls: []llm.ToolCall{discoveryCall(toolInvokeName, `{"name":"schedule_list","arguments":{}}`)}},
		{Content: "done"},
	}}
	r.Providers = func(state.Conversation) (llm.Provider, error) { return p, nil }
	must(t, r.Handle(t.Context(), input(1, 1, 0, 1, "hello")))
	r.Wait()
	r.Config.Limits.ToolDiscovery = "always"
	must(t, r.Handle(t.Context(), input(2, 1, 0, 1, "list reminders")))
	r.Wait()
	if len(p.requests) != 4 {
		t.Fatal(len(p.requests))
	}
	if hasTool(p.requests[0].Tools, toolSearchName) || !hasTool(p.requests[0].Tools, scheduleListName) {
		t.Fatal("changed defaults")
	}
	for _, req := range p.requests[1:] {
		if !reflect.DeepEqual(req.Tools, p.requests[1].Tools) || hasTool(req.Tools, scheduleListName) || !hasTool(req.Tools, toolSearchName) {
			t.Fatal("schema drift")
		}
	}
	msgs := p.requests[3].Messages
	if last := msgs[len(msgs)-1]; !last.Untrusted || last.Name != toolInvokeName || !strings.Contains(last.Content, "live_total") {
		t.Fatalf("missing schedule result: %+v", last)
	}
}

func TestDiscoveryMCPLifecycle(t *testing.T) {
	r, _, _ := fixture(t)
	r.Config.Limits.ToolDiscovery = "always"
	r.Config.MCP.Servers = map[string]config.MCPServer{"docs": {Enabled: true, Transport: "stdio"}}
	server := mcp.NewServer(&mcp.Implementation{Name: "docs", Version: "1"}, nil)
	type args struct {
		ID string `json:"id"`
	}
	var calls atomic.Int32
	mcp.AddTool(server, &mcp.Tool{Name: "lookup", Description: "Find a document"}, func(_ context.Context, _ *mcp.CallToolRequest, a args) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "found " + a.ID}}}, nil, nil
	})
	client, remote := mcp.NewInMemoryTransports()
	session, err := server.Connect(t.Context(), remote, nil)
	must(t, err)
	defer session.Close()
	base := mcpclient.Wrap(noTools{}, r.Config, nil, func(context.Context, string, config.MCPServer) (mcpclient.SDKTransport, error) { return client, nil }, toolSearchName, toolInvokeName)
	d := &discoveryTools{learningTools: &learningTools{base: base, runtime: r, owner: input(1, 1, 0, 1, "")}}
	d.StartTask(t.Context(), nil)
	defer d.CloseTask()
	if !hasTool(d.Schemas(), toolSearchName) {
		t.Fatal("missing search")
	}
	result, err := d.Execute(t.Context(), discoveryCall(toolSearchName, `{"query":"docs__lookup"}`))
	must(t, err)
	if !strings.Contains(result, "docs__lookup") {
		t.Fatal(result)
	}
	d.Schemas()
	result, err = d.Execute(t.Context(), discoveryCall(toolInvokeName, `{"name":"docs__lookup","arguments":{"id":"123"}}`))
	must(t, err)
	if calls.Load() != 1 || !strings.Contains(result, "found 123") {
		t.Fatal(result)
	}
}

func TestAutoDiscoveryThresholds(t *testing.T) {
	for _, tc := range []struct {
		full, compact int
		want          bool
	}{
		{0, 0, false}, {2999, 1000, false}, {3000, 2100, true}, {3000, 2101, false},
		{4000, 2801, false}, {4001, 3000, true}, {5000, 5100, false},
	} {
		if got := autoDiscovery(tc.full, tc.compact); got != tc.want {
			t.Errorf("full=%d compact=%d got %t", tc.full, tc.compact, got)
		}
	}
}

type lateCatalog struct{ discoveryBase }

func (b *lateCatalog) StartTask(context.Context, *redaction.Policy) {
	for i := 0; i < 4; i++ {
		b.tools = append(b.tools, llm.Tool{Name: fmt.Sprintf("docs__item%d", i), Description: strings.Repeat("x", 5000)})
	}
}
func (b *lateCatalog) CloseTask() {}

func TestAutoDiscoveryAfterSetup(t *testing.T) {
	r, _, _ := fixture(t)
	base := &lateCatalog{}
	base.tools = localtools.Schemas()
	d := &discoveryTools{learningTools: &learningTools{base: base, runtime: r, owner: input(1, 1, 0, 1, "")}}
	d.StartTask(t.Context(), nil)
	defer d.CloseTask()
	if !hasTool(d.Schemas(), toolSearchName) {
		t.Fatal("ignored tools loaded at task setup")
	}
	base.tools = base.tools[:len(base.tools)-3]
	if !hasTool(d.Schemas(), toolSearchName) {
		t.Fatal("recomputed discovery mode during task")
	}
}
