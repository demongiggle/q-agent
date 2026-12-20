package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
)

type responsesPartialCall struct{ id, name, arguments string }

// completeResponses adapts qcode's normalized turn representation to the
// OpenAI Responses protocol used by the OpenCode Go Muse, Luna, and Grok
// routes. It intentionally lives beside, rather than inside, the older Chat
// Completions adapter: the two APIs have different continuation semantics.
// Thinking levels are sent as the Responses reasoning object when the model
// advertises them.
func (p *openAIProvider) completeResponses(ctx context.Context, input Request, onText StreamCallback) (Response, error) {
	// Reasoning Responses models reject temperature (Luna returns 400).
	// Omit it and keep the provider default, as the Anthropic adapter does.
	body := map[string]any{
		"model":  input.Model,
		"input":  responsesInput(input.Messages),
		"stream": true,
	}
	for field, value := range thinkingFields(p.ThinkingCapability(input.Model), input.Thinking) {
		body[field] = value
	}
	if len(input.Tools) > 0 {
		tools := make([]map[string]any, 0, len(input.Tools))
		for _, tool := range input.Tools {
			tools = append(tools, map[string]any{"type": "function", "name": tool.Name, "description": tool.Description, "parameters": tool.normalizedParameters()})
		}
		body["tools"] = tools
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Response{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/responses", bytes.NewReader(payload))
	if err != nil {
		return Response{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.userAgent != "" {
		req.Header.Set("User-Agent", p.userAgent)
	}
	if p.sessionID != "" {
		req.Header.Set("x-opencode-session", p.sessionID)
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return Response{}, fmt.Errorf("provider returned %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	return parseResponsesStream(resp.Body, onText)
}

func responsesInput(messages []Message) []any {
	items := make([]any, 0, len(messages))
	for _, message := range messages {
		switch message.Role {
		case "tool":
			items = append(items, map[string]any{"type": "function_call_output", "call_id": message.ToolCallID, "output": message.Content})
		case "assistant":
			// A completed Responses turn can contain encrypted reasoning and
			// function-call items needed by a later tool continuation. Replaying
			// the original output items is more reliable than reconstructing them.
			if len(message.ReasoningDetails) > 0 && json.Valid(message.ReasoningDetails) {
				var saved []json.RawMessage
				if json.Unmarshal(message.ReasoningDetails, &saved) == nil {
					for _, item := range saved {
						items = append(items, item)
					}
					continue
				}
			}
			// Fallback for assistant turns without replayable output (for
			// example history restored without ReasoningDetails). The
			// Responses API rejects input_text on assistant messages, so
			// text must go as output_text. Skip empty text and only send
			// the function_call items for pure tool-call turns.
			if message.Content != "" {
				items = append(items, responsesMessage("assistant", message.Content, nil))
			}
			for _, call := range message.ToolCalls {
				items = append(items, map[string]any{"type": "function_call", "call_id": call.ID, "name": call.Name, "arguments": string(call.Arguments)})
			}
			if message.Content == "" && len(message.ToolCalls) == 0 {
				items = append(items, responsesMessage("assistant", "", nil))
			}
		default:
			items = append(items, responsesMessage(message.Role, message.Content, message.Images))
		}
	}
	return items
}

func responsesMessage(role, text string, images []Image) map[string]any {
	contentType := "input_text"
	if role == "assistant" {
		// The Responses API rejects input_text on assistant messages
		// (400: content type `input_text` is not valid on `assistant`
		// messages). Assistant text must be output_text.
		contentType = "output_text"
	}
	content := make([]map[string]any, 0, len(images)+1)
	if text != "" || len(images) == 0 {
		content = append(content, map[string]any{"type": contentType, "text": text})
	}
	for _, image := range images {
		content = append(content, map[string]any{"type": "input_image", "image_url": "data:" + image.MediaType + ";base64," + base64.StdEncoding.EncodeToString(image.Data)})
	}
	return map[string]any{"role": role, "content": content}
}

type responsesError struct {
	Code    string `json:"code"`
	Param   string `json:"param"`
	Message string `json:"message"`
}

type responsesEvent struct {
	Type        string          `json:"type"`
	Status      int             `json:"status"`
	Delta       string          `json:"delta"`
	OutputIndex int             `json:"output_index"`
	Item        json.RawMessage `json:"item"`
	Response    struct {
		ID     string            `json:"id"`
		Output []json.RawMessage `json:"output"`
		Usage  *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
		Error *responsesError `json:"error"`
	} `json:"response"`
	Message string          `json:"message"`
	Error   *responsesError `json:"error"`
}

// responsesStream assembles the same events from SSE lines and WebSocket frames.
type responsesStream struct {
	result   Message
	usage    *Usage
	output   []json.RawMessage
	done     map[int]json.RawMessage
	partials map[int]*responsesPartialCall
}

func newResponsesStream() *responsesStream {
	return &responsesStream{result: Message{Role: "assistant"}, partials: make(map[int]*responsesPartialCall), done: make(map[int]json.RawMessage)}
}

func parseResponsesStream(reader io.Reader, onText StreamCallback) (Response, error) {
	stream := newResponsesStream()
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var event responsesEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return Response{}, fmt.Errorf("decode Responses stream: %w", err)
		}
		if err := stream.apply(event, onText); err != nil {
			return Response{}, err
		}
	}
	if err := scanner.Err(); err != nil {
		return Response{}, err
	}
	return stream.finish(), nil
}

func (s *responsesStream) apply(event responsesEvent, onText StreamCallback) error {
	if event.Error != nil {
		return fmt.Errorf("Responses: %s", event.Error.Message)
	}
	switch event.Type {
	case "error":
		if event.Message == "" {
			return fmt.Errorf("Responses: stream error")
		}
		return fmt.Errorf("Responses: %s", event.Message)
	case "response.failed", "response.incomplete":
		if event.Response.Error != nil && event.Response.Error.Message != "" {
			return fmt.Errorf("Responses: %s", event.Response.Error.Message)
		}
		return fmt.Errorf("Responses: %s", strings.Replace(event.Type, ".", " ", 1))
	case "response.output_text.delta":
		s.result.Content += event.Delta
		if onText != nil {
			onText(StreamEvent{Kind: StreamOutput, Text: event.Delta})
		}
	case "response.reasoning_summary_text.delta":
		s.result.Thinking += event.Delta
		if onText != nil {
			onText(StreamEvent{Kind: StreamThinking, Text: event.Delta})
		}
	case "response.output_item.added":
		var item struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		if err := json.Unmarshal(event.Item, &item); err != nil {
			return err
		}
		if item.Type == "function_call" {
			s.partials[event.OutputIndex] = &responsesPartialCall{id: item.CallID, name: item.Name, arguments: item.Arguments}
		}
	case "response.output_item.done":
		if len(event.Item) > 0 {
			s.done[event.OutputIndex] = event.Item
		}
	case "response.function_call_arguments.delta":
		part := s.partials[event.OutputIndex]
		if part == nil {
			part = &responsesPartialCall{}
			s.partials[event.OutputIndex] = part
		}
		part.arguments += event.Delta
	case "response.completed":
		s.output = event.Response.Output
		if len(s.output) == 0 {
			// Never compact a sparse set of done events. Shifting an
			// index can duplicate a tool call already assembled from deltas.
			for i := range len(s.done) {
				item, ok := s.done[i]
				if !ok {
					s.output = nil
					break
				}
				s.output = append(s.output, item)
			}
		}
		if u := event.Response.Usage; u != nil {
			s.usage = &Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens}
		}
	}
	return nil
}

func (s *responsesStream) finish() Response {
	result, completedOutput, partials := s.result, s.output, s.partials
	if len(completedOutput) > 0 {
		result.ReasoningDetails, _ = json.Marshal(completedOutput)
		responsesCompletedOutput(&result, completedOutput, partials)
	}
	for _, index := range slices.Sorted(maps.Keys(partials)) {
		part := partials[index]
		if part.name == "" {
			continue
		}
		arguments := json.RawMessage(part.arguments)
		if !json.Valid(arguments) {
			arguments = json.RawMessage(`{}`)
		}
		result.ToolCalls = append(result.ToolCalls, ToolCall{ID: part.id, Name: part.name, Arguments: arguments})
	}
	return Response{Message: result, Usage: s.usage}
}

func responsesCompletedOutput(result *Message, output []json.RawMessage, partials map[int]*responsesPartialCall) {
	for index, raw := range output {
		var item struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(raw, &item) != nil {
			continue
		}
		if item.Type == "function_call" {
			part := partials[index]
			if part == nil {
				part = &responsesPartialCall{}
				partials[index] = part
			}
			if part.id == "" {
				part.id = item.CallID
			}
			if part.name == "" {
				part.name = item.Name
			}
			if part.arguments == "" {
				part.arguments = item.Arguments
			}
			continue
		}
		if item.Type == "message" && result.Content == "" {
			for _, block := range item.Content {
				if block.Type == "output_text" {
					result.Content += block.Text
				}
			}
		}
	}
}
