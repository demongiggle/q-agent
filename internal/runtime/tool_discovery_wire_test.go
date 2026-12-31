package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"q-agent/internal/agent"
	"q-agent/internal/chatgptoauth"
	"q-agent/internal/llm"
	"q-agent/internal/localtools"
)

// SIWC enables WebSocket only for the official URL. Route every request
// from this test client (including catalog requests) to the local fixture.
type discoveryTransport struct{ endpoint *url.URL }

func (d discoveryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	local := r.Clone(r.Context())
	local.URL.Scheme, local.URL.Host, local.Host = d.endpoint.Scheme, d.endpoint.Host, d.endpoint.Host
	return http.DefaultTransport.RoundTrip(local)
}

func TestDiscoveryProviderWire(t *testing.T) {
	for _, provider := range []string{"chatgpt", "openai"} {
		for _, extended := range []int{0, 40} {
			for _, enabled := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/extra%d/discovery%v", provider, extended, enabled), func(t *testing.T) {
					testDiscoveryWire(t, provider, extended, enabled)
				})
			}
		}
	}
}

func testDiscoveryWire(t *testing.T, provider string, extra int, enabled bool) {
	t.Helper()
	r, _, _ := fixture(t)
	r.Sink = &confirmSink{}
	r.Learning.Enabled = true
	r.Learning.Recall.ChatEnabled = true
	m := input(1, 1, 0, 1, "List my schedules")
	base := &discoveryBase{tools: localtools.Schemas()}
	for i := 0; i < extra; i++ {
		base.tools = append(base.tools, llm.Tool{Name: fmt.Sprintf("docs__lookup_%02d", i), Description: "Find public references by keyword with optional pagination.", Parameters: object(map[string]any{"query": map[string]any{"type": "string"}, "offset": map[string]any{"type": "integer"}}, "query")})
	}
	memory := &memoryTools{scheduleTools: &scheduleTools{base: base, runtime: r, owner: m}, interactive: true}
	clock := &timeTools{base: memory, runtime: r, owner: m}
	all := &learningTools{base: clock, runtime: r, owner: m}
	toolbox := &discoveryTools{learningTools: all}
	// The default should keep the built-ins native and defer the larger
	// catalog. Only override it for the two opposite comparison cases.
	if enabled && extra == 0 {
		r.Config.Limits.ToolDiscovery = "always"
	}
	if !enabled && extra > 0 {
		r.Config.Limits.ToolDiscovery = "never"
	}
	calls := []llm.ToolCall{discoveryCall(scheduleListName, "{}")}
	if enabled {
		calls = []llm.ToolCall{discoveryCall(toolSearchName, `{"query":"schedule_list"}`), discoveryCall(toolInvokeName, `{"name":"schedule_list","arguments":{}}`)}
	}
	for i := range calls {
		calls[i].ID = fmt.Sprintf("c%d", i)
	}
	frames := make(chan json.RawMessage, len(calls)+1)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/models") {
			fmt.Fprint(w, `{"models":[{"slug":"test","display_name":"test"}]}`)
			return
		}
		step := int(requests.Add(1)) - 1
		if provider == "openai" {
			if step > len(calls) {
				http.Error(w, "unexpected replay", 500)
				return
			}
			var raw json.RawMessage
			if err := json.NewDecoder(req.Body).Decode(&raw); err != nil {
				t.Error(err)
				return
			}
			frames <- raw
			delta := map[string]any{"content": "done"}
			if step < len(calls) {
				c := calls[step]
				delta = map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": c.ID, "type": "function", "function": map[string]any{"name": c.Name, "arguments": string(c.Arguments)}}}}
			}
			data, _ := json.Marshal(delta)
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}]}\n\ndata: [DONE]\n\n", data)
			return
		}
		if step != 0 {
			http.Error(w, "unexpected reconnect", 500)
			return
		}
		conn, err := websocket.Accept(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(1 << 20)
		for i := 0; i <= len(calls); i++ {
			_, raw, err := conn.Read(req.Context())
			if err != nil {
				t.Error(err)
				return
			}
			frames <- raw
			event := map[string]any{"type": "response.output_text.delta", "delta": "done"}
			if i < len(calls) {
				c := calls[i]
				event = map[string]any{"type": "response.output_item.done", "output_index": 0, "item": map[string]any{"type": "function_call", "call_id": c.ID, "name": c.Name, "arguments": string(c.Arguments)}}
			}
			data, _ := json.Marshal(event)
			done := fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","output":[]}}`, i)
			for _, msg := range [][]byte{data, []byte(done)} {
				if err := conn.Write(req.Context(), websocket.MessageText, msg); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}))
	defer srv.Close()
	endpoint, err := url.Parse(srv.URL)
	must(t, err)
	cfg := llm.Config{HTTP: &http.Client{Transport: discoveryTransport{endpoint}}, APIKey: "fixture"}
	if provider == "chatgpt" {
		cfg.ChatGPTOAuthPath = filepath.Join(t.TempDir(), "auth.json")
		must(t, chatgptoauth.Save(cfg.ChatGPTOAuthPath, chatgptoauth.Tokens{ClientID: "oaiapp_fixture", IDToken: "fixture-id", AccessToken: "fixture-access", RefreshToken: "fixture-refresh", ExpiresAt: time.Now().Add(time.Hour).Unix(), Scopes: []string{chatgptoauth.PlanScope}}))
	}
	p, err := llm.New(provider, cfg)
	must(t, err)
	defer closeProvider(p)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	result, err := agent.Run(ctx, p, toolbox, nil, m.Text, agent.Options{Model: "test", MaxSteps: len(calls) + 1})
	must(t, err)
	if result.Answer != "done" || len(frames) != len(calls)+1 {
		t.Fatalf("unexpected result %+v frames=%d", result, len(frames))
	}
	var initial json.RawMessage
	for i := 0; i <= len(calls); i++ {
		raw := <-frames
		var frame struct {
			Tools    json.RawMessage
			Previous string `json:"previous_response_id"`
			Input    []json.RawMessage
		}
		must(t, json.Unmarshal(raw, &frame))
		if i == 0 {
			initial = frame.Tools
		}
		if !bytes.Equal(initial, frame.Tools) || bytes.Contains(initial, []byte(`"name":"tool_search"`)) != enabled {
			t.Fatal("unstable provider tools")
		}
		if i > 0 && provider == "chatgpt" && (frame.Previous != fmt.Sprintf("r%d", i-1) || len(frame.Input) != 1) {
			t.Fatalf("step %d lost WS delta", i)
		}
		if i == len(calls) && !bytes.Contains(raw, []byte("live_total")) {
			t.Fatal("missing schedule_list output")
		}
		if os.Getenv("Q_AGENT_DISCOVERY_TRACE") == "1" {
			t.Logf("DISCOVERY_FRAME %s %d %t %d %s", provider, extra, enabled, i, raw)
		}
	}
}
