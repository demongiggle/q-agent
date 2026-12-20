package llm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Each runtime task owns a provider. Never share a response ID across
// connections, even when the next task restores the same prompt cache key.
type chatGPTSocket struct {
	mu                           sync.Mutex
	client                       *http.Client
	url                          string
	conn                         *websocket.Conn
	tokenHash                    [32]byte
	opened, lastUsed, retryAfter time.Time
	previous                     responsePrefix
}

type responsePrefix struct {
	id     string
	count  int
	digest []byte
}

var errUseHTTP = errors.New("ChatGPT WebSocket unavailable")
var errUnauthorized = errors.New("ChatGPT returned 401 Unauthorized")

func (p *chatGPTProvider) Close() error {
	if s := p.socket; s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.reset()
	}
	return nil
}

func (s *chatGPTSocket) reset() {
	if s.conn != nil {
		s.conn.CloseNow()
		s.conn = nil
	}
	s.previous = responsePrefix{}
}

func (s *chatGPTSocket) connect(ctx context.Context, token string) error {
	key := sha256.Sum256([]byte(token))
	if s.conn != nil && (s.tokenHash != key || time.Since(s.opened) >= 55*time.Minute || time.Since(s.lastUsed) >= 15*time.Minute) {
		s.reset()
	}
	if s.conn != nil {
		return nil
	}
	if time.Now().Before(s.retryAfter) {
		return errUseHTTP
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, s.url, &websocket.DialOptions{
		HTTPClient: s.client,
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return errUnauthorized
		}
		s.retryAfter = time.Now().Add(30 * time.Second)
		return errUseHTTP
	}
	conn.SetReadLimit(64 << 20)
	s.conn, s.tokenHash, s.opened = conn, key, time.Now()
	return nil
}

// Hash the wire settings (including instructions) followed by every input
// item. The assistant's exact replayed output must also match before we can
// drop it from the next frame. Keep no tool results or prompts in the cache.
func (prev responsePrefix) frame(body map[string]any) (map[string]any, hash.Hash, error) {
	frame := maps.Clone(body)
	items := frame["input"].([]any)
	delete(frame, "input")
	delete(frame, "stream")
	frame["type"] = "response.create"
	h := sha256.New()
	enc := json.NewEncoder(h)
	if err := enc.Encode(frame); err != nil {
		return nil, nil, err
	}
	frame["input"] = items
	for i, item := range items {
		if i == prev.count && prev.id != "" && bytes.Equal(h.Sum(nil), prev.digest) {
			frame["previous_response_id"] = prev.id
			frame["input"] = items[i:]
		}
		if err := enc.Encode(item); err != nil {
			return nil, nil, err
		}
	}
	return frame, h, nil
}

func (s *chatGPTSocket) complete(ctx context.Context, token string, body map[string]any, onText StreamCallback) (Response, error) {
	// Concurrent callers can always use the independent full HTTP path.
	if !s.mu.TryLock() {
		return Response{}, errUseHTTP
	}
	defer s.mu.Unlock()
	if err := s.connect(ctx, token); err != nil {
		return Response{}, err
	}
	frame, h, err := s.previous.frame(body)
	if err != nil {
		return Response{}, err
	}
	s.previous = responsePrefix{}
	for {
		event, stream, started, err := s.exchange(ctx, frame, onText)
		if err == nil {
			s.lastUsed = time.Now()
			if event.Response.ID != "" && len(stream.output) > 0 {
				enc := json.NewEncoder(h)
				for _, item := range stream.output {
					if err := enc.Encode(item); err != nil {
						return Response{}, err
					}
				}
				s.previous = responsePrefix{event.Response.ID, len(body["input"].([]any)) + len(stream.output), h.Sum(nil)}
			}
			return stream.finish(), nil
		}
		// Only an explicit rejection before any response events is safe
		// to replay. A stale ID gets one full frame on this connection.
		if !started && event.Type == "error" && event.Error != nil && frame["previous_response_id"] != nil &&
			(event.Error.Code == "previous_response_not_found" || event.Error.Param == "previous_response_id") {
			delete(frame, "previous_response_id")
			frame["input"] = body["input"]
			continue
		}
		s.reset()
		if ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		if !started && event.Type == "error" {
			if event.Status == http.StatusUnauthorized {
				return Response{}, errUnauthorized
			}
			if event.Error != nil && event.Error.Param == "prompt_cache_key" {
				delete(body, "prompt_cache_key")
				return Response{}, errUseHTTP
			}
			if event.Error != nil && event.Error.Code == "websocket_connection_limit_reached" {
				return Response{}, errUseHTTP
			}
		}
		return Response{}, err
	}
}

// exchange reads exactly one response. Transport failures before the first
// event can fall back to SSE. Never replay a partially consumed stream.
func (s *chatGPTSocket) exchange(ctx context.Context, frame map[string]any, onText StreamCallback) (responsesEvent, *responsesStream, bool, error) {
	var event responsesEvent
	data, err := json.Marshal(frame)
	if err != nil {
		return event, nil, false, err
	}
	writeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = s.conn.Write(writeCtx, websocket.MessageText, data)
	cancel()
	if err != nil {
		return event, nil, false, errUseHTTP
	}
	stream := newResponsesStream()
	started := false
	for {
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		_, raw, err := s.conn.Read(readCtx)
		cancel()
		if err != nil {
			if !started {
				err = errUseHTTP
			}
			return responsesEvent{}, nil, started, err
		}
		event = responsesEvent{}
		if err := json.Unmarshal(raw, &event); err != nil {
			return responsesEvent{}, nil, started, fmt.Errorf("decode Responses frame: %w", err)
		}
		switch event.Type {
		case "codex.response.metadata", "response.metadata", "responsesapi.websocket_timing":
			continue
		}
		if err := stream.apply(event, onText); err != nil {
			return event, nil, started, err
		}
		if event.Type == "response.completed" {
			return event, stream, true, nil
		}
		started = true
	}
}
