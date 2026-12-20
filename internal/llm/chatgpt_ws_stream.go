package llm

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

type chatGPTWSError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type chatGPTWSEvent struct {
	Type        string          `json:"type"`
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
		Error *chatGPTWSError `json:"error"`
	} `json:"response"`
	Message string          `json:"message"`
	Error   *chatGPTWSError `json:"error"`
}

// chatGPTWSStream handles SIWC WebSocket frames only. SSE keeps its own event contract.
type chatGPTWSStream struct {
	result   Message
	usage    *Usage
	output   []json.RawMessage
	done     map[int]json.RawMessage
	partials map[int]*responsesPartialCall
}

func newChatGPTWSStream() *chatGPTWSStream {
	return &chatGPTWSStream{result: Message{Role: "assistant"}, partials: make(map[int]*responsesPartialCall), done: make(map[int]json.RawMessage)}
}

func (s *chatGPTWSStream) apply(event chatGPTWSEvent, onText StreamCallback) error {
	if event.Error != nil {
		if event.Error.Code != "" {
			return fmt.Errorf("ChatGPT WebSocket error %s: %s", event.Error.Code, event.Error.Message)
		}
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

func (s *chatGPTWSStream) finish() Response {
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
