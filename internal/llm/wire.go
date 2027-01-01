package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// wireEndpoint carries the HTTP identity shared by the streaming wire
// protocols (Chat Completions, Responses, Anthropic Messages). Provider
// types own their catalogs, routing, and model-info policy; these helpers
// own only request encoding, headers, and stream parsing per protocol.
type wireEndpoint struct {
	baseURL   string
	apiKey    string
	client    HTTPDoer
	userAgent string
	sessionID string
}

func (w wireEndpoint) applyCommonHeaders(req *http.Request) {
	if w.userAgent != "" {
		req.Header.Set("User-Agent", w.userAgent)
	}
	if w.sessionID != "" {
		req.Header.Set("x-opencode-session", w.sessionID)
	}
}

func (w wireEndpoint) applyBearerHeaders(req *http.Request) {
	w.applyCommonHeaders(req)
	if w.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+w.apiKey)
	}
}

func (w wireEndpoint) applyAPIKeyHeaders(req *http.Request) {
	w.applyCommonHeaders(req)
	if w.apiKey != "" {
		req.Header.Set("x-api-key", w.apiKey)
	}
}

func (w wireEndpoint) newRequest(ctx context.Context, method, path string, body []byte) (*http.Request, error) {
	payload := bytes.NewReader(body)
	if body == nil {
		payload = bytes.NewReader(nil)
	}
	return http.NewRequestWithContext(ctx, method, w.baseURL+path, payload)
}

func readProviderError(resp *httpResponse) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return fmt.Errorf("provider returned %s: %s", resp.Status, strings.TrimSpace(string(data)))
}

func completeChatCompletions(ctx context.Context, w wireEndpoint, capability ThinkingCapability, includeTemperature bool, input Request, onText StreamCallback) (Response, error) {
	messages := make([]openAIMessage, 0, len(input.Messages))
	for _, message := range input.Messages {
		converted := openAIMessage{Role: message.Role, Content: openAIContent(message), Name: message.Name, ToolCallID: message.ToolCallID}
		if message.Role == "assistant" {
			switch capability.ReplayFormat {
			case ThinkingReplayReasoningContent:
				// DeepSeek-compatible models require this field on every
				// replayed assistant turn while thinking is active, including an
				// empty value for messages that did not emit visible reasoning.
				reasoning := message.Thinking
				converted.ReasoningContent = &reasoning
			case ThinkingReplayReasoningDetails:
				converted.ReasoningDetails = message.ReasoningDetails
			}
		}
		for i, call := range message.ToolCalls {
			item := openAIToolCall{Index: i, ID: call.ID, Type: "function"}
			item.Function.Name = call.Name
			item.Function.Arguments = string(call.Arguments)
			converted.ToolCalls = append(converted.ToolCalls, item)
		}
		messages = append(messages, converted)
	}
	tools := make([]openAITool, 0, len(input.Tools))
	for _, tool := range input.Tools {
		tool.Parameters = tool.normalizedParameters()
		tools = append(tools, openAITool{Type: "function", Function: tool})
	}
	body := map[string]any{"stream_options": map[string]any{"include_usage": true}, "model": input.Model, "messages": messages, "stream": true}
	if includeTemperature {
		body["temperature"] = input.Temperature
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	for field, value := range thinkingFields(capability, input.Thinking) {
		body[field] = value
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Response{}, err
	}
	req, err := w.newRequest(ctx, http.MethodPost, "/chat/completions", payload)
	if err != nil {
		return Response{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	w.applyBearerHeaders(req)
	resp, err := w.client.Do(req)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Response{}, readProviderError(resp)
	}
	return parseOpenAIStream(resp.Body, onText)
}
