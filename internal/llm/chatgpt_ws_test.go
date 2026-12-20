package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"q-agent/internal/chatgptoauth"
)

func TestChatGPTTransportSelection(t *testing.T) {
	for _, tc := range []struct {
		cfg             Config
		wantWS, wantKey bool
	}{
		{Config{}, true, true},
		{Config{HTTP: &http.Client{}, ChatGPTTransport: "websocket"}, true, true},
		{Config{ChatGPTTransport: "http"}, false, true},
		{Config{HTTP: doerFunc(nil)}, false, true},
		{Config{BaseURL: "https://custom.test/v1", ChatGPTTransport: "websocket"}, false, false},
	} {
		provider, err := newChatGPT(tc.cfg)
		if err != nil {
			t.Fatal(err)
		}
		p := provider.(*chatGPTProvider)
		if (p.socket != nil) != tc.wantWS || (p.SessionIdentity() != "") != tc.wantKey {
			t.Errorf("wrong transport or key for %+v", tc.cfg)
		}
	}
	a, _ := newChatGPT(Config{})
	b, _ := newChatGPT(Config{})
	id := a.(*chatGPTProvider).SessionIdentity()
	p := b.(*chatGPTProvider)
	if id == p.SessionIdentity() {
		t.Fatal("shared key")
	}
	if err := p.RestoreSessionIdentity(id); err != nil || p.SessionIdentity() != id {
		t.Fatal("restore failed", err)
	}
	if err := p.RestoreSessionIdentity("not a routing key"); err == nil {
		t.Fatal("accepted arbitrary identity")
	}
}

const wsToolDone = `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"c1","name":"read","arguments":"{}"}}`
const wsCompleted = `{"type":"response.completed","response":{"id":"r1","output":[],"usage":{"input_tokens":15,"output_tokens":4}}}`

type testFrame struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions"`
	Key          string            `json:"prompt_cache_key"`
	Previous     string            `json:"previous_response_id"`
	Store        *bool             `json:"store"`
	Stream       *bool             `json:"stream"`
	Input        []json.RawMessage `json:"input"`
}

// Exercise the real handshake, frames, and SSE fallback with local endpoints.
func localChatGPT(t *testing.T, handler http.HandlerFunc) *chatGPTProvider {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	provider, err := newChatGPT(Config{HTTP: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	p := provider.(*chatGPTProvider)
	p.socket.url = server.URL + "/responses"
	p.baseURL = server.URL
	t.Cleanup(func() { p.Close() })
	return p
}

func TestChatGPTToolContinuation(t *testing.T) {
	var connections atomic.Int32
	frames := make(chan testFrame, 4)
	p := localChatGPT(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer access" || r.Header.Get("ChatGPT-Account-Id") != "" {
			t.Error("wrong SIWC headers")
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		connections.Add(1)
		for _, events := range [][]string{
			{wsToolDone, wsCompleted},
			{`{"type":"error","error":{"code":"previous_response_not_found"}}`},
			{`{"type":"response.output_text.delta","delta":"ok"}`, wsCompleted},
		} {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				t.Error(err)
				return
			}
			var f testFrame
			if err := json.Unmarshal(raw, &f); err != nil {
				t.Error(err)
				return
			}
			frames <- f
			for _, e := range events {
				if err := conn.Write(r.Context(), websocket.MessageText, []byte(e)); err != nil {
					t.Error(err)
					return
				}
			}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	creds := chatgptoauth.Tokens{AccessToken: "access"}
	req := Request{Model: "test", Messages: []Message{{Role: "system", Content: "rules"}, {Role: "user", Content: "read a file"}}, Tools: []Tool{{Name: "read"}}}
	resp, err := p.doCodex(ctx, req, creds, nil)
	if err != nil || len(resp.Message.ToolCalls) != 1 || resp.Usage == nil || resp.Usage.InputTokens != 15 {
		t.Fatalf("first response %+v, %v", resp, err)
	}
	req.Messages = append(req.Messages, resp.Message, Message{Role: "tool", ToolCallID: "c1", Content: "contents"})
	var text string
	_, err = p.doCodex(ctx, req, creds, func(e StreamEvent) { text += e.Text })
	if err != nil || text != "ok" || connections.Load() != 1 {
		t.Fatalf("text=%q, connections=%d, err=%v", text, connections.Load(), err)
	}
	for i, want := range []int{1, 1, 3} {
		f := <-frames
		if f.Type != "response.create" || f.Instructions != "rules" || f.Key != p.cacheKey || f.Store == nil || *f.Store || f.Stream != nil || len(f.Input) != want {
			t.Fatalf("frame %d: %+v", i, f)
		}
		if i == 1 {
			if f.Previous != "r1" || !strings.Contains(string(f.Input[0]), "function_call_output") {
				t.Fatalf("not a delta: %+v", f)
			}
		} else if f.Previous != "" {
			t.Fatalf("unexpected continuation %d", i)
		}
	}
}

func TestChatGPTPrefixRequiresStrictExtension(t *testing.T) {
	body := map[string]any{"model": "m", "instructions": "rules", "tools": "t", "reasoning": "low", "input": []any{"question", "output"}}
	_, h, err := (responsePrefix{}).frame(body)
	if err != nil {
		t.Fatal(err)
	}
	prev := responsePrefix{"r", 2, h.Sum(nil)}
	for _, key := range []string{"same", "model", "instructions", "tools", "reasoning", "history", "output", "append"} {
		body := maps.Clone(body)
		items := []any{"question", "output", "new"}
		switch key {
		case "history":
			items[0] = "edited"
		case "output":
			items[1] = "edited"
		case "same":
			items = items[:2]
		case "append":
		default:
			body[key] = "changed"
		}
		body["input"] = items
		frame, _, err := prev.frame(body)
		if err != nil || (frame["previous_response_id"] != nil) != (key == "append") {
			t.Fatalf("%s: %+v %v", key, frame, err)
		}
	}
}

func TestChatGPTFallbackBoundary(t *testing.T) {
	for _, mode := range []string{"dial", "drop", "limit", "partial", "unauthorized", "cache-rejected"} {
		t.Run(mode, func(t *testing.T) {
			var posts atomic.Int32
			p := localChatGPT(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					n := posts.Add(1)
					var f testFrame
					if err := json.NewDecoder(r.Body).Decode(&f); err != nil || f.Stream == nil || !*f.Stream || f.Previous != "" || len(f.Input) != 1 {
						t.Error("invalid HTTP fallback")
					}
					if mode == "cache-rejected" && n == 1 {
						http.Error(w, "unsupported prompt_cache_key", 400)
						return
					}
					if (n == 1) != (f.Key != "") {
						t.Error("wrong cache key fallback")
					}
					fmt.Fprintln(w, "data: "+wsCompleted)
					return
				}
				if mode == "dial" || mode == "cache-rejected" {
					http.Error(w, "no upgrade", 403)
					return
				}
				if mode == "unauthorized" {
					http.Error(w, "expired", 401)
					return
				}
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				if _, _, err := conn.Read(r.Context()); err != nil {
					t.Error(err)
					return
				}
				for _, event := range map[string][]string{
					"limit":   {`{"type":"error","error":{"code":"websocket_connection_limit_reached"}}`},
					"partial": {`{"type":"response.output_text.delta","delta":"one"}`, `{"type":"error","status":401,"error":{"message":"401 Unauthorized"}}`},
				}[mode] {
					conn.Write(r.Context(), websocket.MessageText, []byte(event))
				}
			})
			var text string
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := p.doCodex(ctx, Request{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}, chatgptoauth.Tokens{AccessToken: "access"}, func(e StreamEvent) { text += e.Text })
			switch mode {
			case "partial":
				if text != "one" || err == nil || err == errUnauthorized || posts.Load() != 0 {
					t.Fatalf("replayed partial stream %q: %v", text, err)
				}
			case "unauthorized":
				if err != errUnauthorized || posts.Load() != 0 {
					t.Fatalf("lost handshake 401: %v", err)
				}
			default:
				want := int32(1)
				if mode == "cache-rejected" {
					want = 2
				}
				if err != nil || posts.Load() != want {
					t.Fatalf("posts=%d err=%v", posts.Load(), err)
				}
			}
		})
	}
}

func TestChatGPTConnectionRotation(t *testing.T) {
	var connections atomic.Int32
	p := localChatGPT(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		connections.Add(1)
		_, raw, err := conn.Read(r.Context())
		if err != nil {
			t.Error(err)
			return
		}
		var f testFrame
		if err := json.Unmarshal(raw, &f); err != nil || f.Previous != "" {
			t.Error("reused response ID after rotation")
		}
		for _, event := range []string{wsToolDone, wsCompleted} {
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(event)); err != nil {
				t.Error(err)
				return
			}
		}
		// Leave the socket open until the client rotates or closes it.
		if _, _, err := conn.Read(r.Context()); err == nil {
			t.Error("unexpected reuse")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := Request{Model: "m", Messages: []Message{{Role: "user", Content: "read"}}}
	for i, token := range []string{"first", "rotated", "rotated", "rotated"} {
		switch i {
		case 2:
			p.socket.lastUsed = time.Now().Add(-16 * time.Minute)
		case 3:
			p.socket.opened = time.Now().Add(-56 * time.Minute)
		}
		resp, err := p.doCodex(ctx, req, chatgptoauth.Tokens{AccessToken: token}, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Messages = append(req.Messages, resp.Message, Message{Role: "tool", ToolCallID: "c1", Content: "contents"})
	}
	p.Close()
	if connections.Load() != 4 || p.socket.conn != nil || p.socket.previous.id != "" {
		t.Fatal("connection or prefix survived close")
	}
}
