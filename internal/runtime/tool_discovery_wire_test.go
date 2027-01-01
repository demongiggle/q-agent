package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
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
	"q-agent/internal/config"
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
					testDiscoveryWire(t, provider, extended, enabled, false)
				})
			}
		}
	}
}

func TestViewImageWire(t *testing.T) {
	for _, provider := range []string{"chatgpt", "openai"} {
		t.Run(provider, func(t *testing.T) { testDiscoveryWire(t, provider, 40, true, true) })
	}
}

func testDiscoveryWire(t *testing.T, provider string, extra int, enabled, view bool) {
	t.Helper()
	r, _, _ := fixture(t)
	r.Sink = &interactionSink{}
	t.Setenv(imageKeyEnv, "mock-image-key")
	r.Config.ImageGeneration = config.ImageGeneration{Provider: "openai", Model: "gpt-image-1-mini", ChatID: 1, UserID: 1}
	t.Setenv(speechKeyEnv, "mock-speech-key")
	r.Config.Speech = config.Speech{Provider: "openai", ChatID: 1, UserID: 1}
	r.Config.HTTPAPI = map[string]config.HTTPEndpoint{"reports": {URL: "https://example.com/reports", ChatID: 1, UserID: 1, Methods: []string{"GET", "POST"}, QueryKeys: []string{"day"}, BearerEnv: "Q_AGENT_HTTP_REPORTS_TOKEN"}}
	r.Learning.Enabled = true
	r.Learning.Schedule.Enabled = true
	r.Learning.Permissions.IncludePrivateChats = true
	r.Learning.Recall.ChatEnabled = true
	m := input(1, 1, 0, 1, "List my schedules")
	m.MessageID = 10
	base := &discoveryBase{tools: localtools.Schemas()}
	for i := 0; i < extra; i++ {
		base.tools = append(base.tools, llm.Tool{Name: fmt.Sprintf("docs__lookup_%02d", i), Description: "Find public references by keyword with optional pagination.", Parameters: object(map[string]any{"query": map[string]any{"type": "string"}, "offset": map[string]any{"type": "integer"}}, "query")})
	}
	memory := &memoryTools{scheduleTools: &scheduleTools{base: base, runtime: r, owner: m}, interactive: true}
	uploads := &uploadTools{memoryTools: memory, root: t.TempDir()}
	plans := &taskTools{viewTools: &viewTools{uploadTools: uploads}}
	all := &learningTools{base: plans, runtime: r, owner: m}
	toolbox := &discoveryTools{learningTools: all}
	// The full private chat now crosses the auto threshold even without MCP.
	// Override only for the native comparison. Small catalogs are covered
	// by TestDiscoveryRuntimeModes.
	if !enabled {
		r.Config.Limits.ToolDiscovery = "never"
	}
	calls := []llm.ToolCall{discoveryCall(scheduleListName, "{}")}
	if enabled {
		calls = []llm.ToolCall{discoveryCall(toolSearchName, `{"query":"schedule_list"}`), discoveryCall(toolInvokeName, `{"name":"schedule_list","arguments":{}}`)}
	}
	if view {
		m.Text = "Inspect the chart"
		must(t, os.WriteFile(filepath.Join(uploads.root, "chart.png"), chartPNG(t, 16, 8), 0600))
		calls = []llm.ToolCall{discoveryCall(toolSearchName, `{"query":"view_image"}`), discoveryCall(toolInvokeName, `{"name":"view_image","arguments":{"path":"chart.png"}}`)}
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
	opts := agent.Options{Model: "test", MaxSteps: len(calls) + 1}
	if view {
		opts.Model = "gpt-4o"
		v := &viewTools{uploadTools: uploads, provider: p, model: opts.Model, vision: llm.SupportsImageInput(p, opts.Model)}
		plans.viewTools = v
		opts.TakeToolImages = v.takeImages
	}
	result, err := agent.Run(ctx, p, toolbox, nil, m.Text, opts)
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
		if bytes.Contains(raw, []byte("Q_AGENT_HTTP_REPORTS_TOKEN")) || bytes.Contains(raw, []byte("example.com/reports")) || bytes.Contains(frame.Tools, []byte(`"name":"http_request"`)) == enabled {
			t.Fatal("unexpected HTTP API exposure")
		}
		if !bytes.Equal(initial, frame.Tools) || bytes.Contains(initial, []byte(`"name":"tool_search"`)) != enabled {
			t.Fatal("unstable provider tools")
		}
		delta := 1
		if view && i == len(calls) {
			delta = 2
			const prefix = "data:image/png;base64,"
			_, tail, ok := strings.Cut(string(raw), prefix)
			if !ok || !bytes.Contains(raw, []byte("original_width")) {
				t.Fatal("missing preview or metadata")
			}
			encoded, _, _ := strings.Cut(tail, `"`)
			data, err := base64.StdEncoding.DecodeString(encoded)
			must(t, err)
			img, err := png.Decode(bytes.NewReader(data))
			must(t, err)
			if img.Bounds().Dx() != 16 || img.Bounds().Dy() != 8 {
				t.Fatal("wrong preview")
			}
		}
		if i > 0 && provider == "chatgpt" && (frame.Previous != fmt.Sprintf("r%d", i-1) || len(frame.Input) != delta) {
			t.Fatalf("step %d lost WS delta", i)
		}
		if !view && i == len(calls) && !bytes.Contains(raw, []byte("live_total")) {
			t.Fatal("missing schedule_list output")
		}
		if !view && os.Getenv("Q_AGENT_DISCOVERY_TRACE") == "1" {
			t.Logf("DISCOVERY_FRAME %s %d %t %d %s", provider, extra, enabled, i, raw)
		}
	}
}
