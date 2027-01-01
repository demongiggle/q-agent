package llm

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const openAIBaseURL = "https://api.openai.com/v1"

// openAIProvider implements the OpenAI API proper (Chat Completions wire,
// official-endpoint model metadata). OpenCode Go is a separate provider
// type (see opencode_go.go); it shares only the wire encoders in wire.go,
// responses.go, and anthropic.go.
type openAIProvider struct {
	vision    *ImageCapabilities
	baseURL   string
	apiKey    string
	client    HTTPDoer
	modelMeta *ProviderModelMeta
}

func (p *openAIProvider) wire() wireEndpoint {
	return wireEndpoint{baseURL: p.baseURL, apiKey: p.apiKey, client: p.client}
}

func init() {
	Register("openai", newOpenAI)
}

func newOpenAI(config Config) (Provider, error) {
	baseURL := strings.TrimRight(config.BaseURL, "/")
	if baseURL == "" {
		baseURL = openAIBaseURL
	}
	return &openAIProvider{
		vision:    config.ImageCapabilities,
		baseURL:   baseURL,
		apiKey:    config.APIKey,
		client:    httpClient(config),
		modelMeta: config.ModelMeta,
	}, nil
}

// IsOfficialOpenAIEndpoint reports whether baseURL selects OpenAI's default
// endpoint. An empty URL means the built-in endpoint will be used.
func IsOfficialOpenAIEndpoint(baseURL string) bool {
	baseURL = strings.TrimRight(baseURL, "/")
	return baseURL == "" || baseURL == openAIBaseURL
}

func (p *openAIProvider) Name() string { return "openai" }

func (p *openAIProvider) Models(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, readProviderError(resp)
	}
	var payload struct {
		Data []struct {
			ID           string          `json:"id"`
			Input        json.RawMessage `json:"input_modalities"`
			Modalities   json.RawMessage `json:"modalities"`
			Architecture json.RawMessage `json:"architecture"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode provider models: %w", err)
	}
	vision := map[string]bool{}
	models := make([]string, 0, len(payload.Data))
	for _, model := range payload.Data {
		if model.ID != "" {
			models = append(models, model.ID)
			// Optional metadata must never invalidate the list of selectable IDs.
			raw := model.Input
			if len(raw) == 0 && len(model.Modalities) > 0 {
				var meta struct {
					Input json.RawMessage `json:"input"`
				}
				if json.Unmarshal(model.Modalities, &meta) == nil {
					raw = meta.Input
				}
			}
			if len(raw) == 0 && len(model.Architecture) > 0 {
				var arch struct {
					Input json.RawMessage `json:"input_modalities"`
				}
				if json.Unmarshal(model.Architecture, &arch) == nil {
					raw = arch.Input
				}
			}
			if yes, ok := advertisedImageInput(raw); ok {
				vision[model.ID] = yes
			}
		}
	}
	p.vision.replace(p.Name(), p.baseURL, vision)
	return models, nil
}

type openAITool struct {
	Type     string `json:"type"`
	Function Tool   `json:"function"`
}

type openAIToolCall struct {
	Index    int    `json:"index,omitempty"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
	} `json:"function"`
}

type openAIMessage struct {
	Role             string           `json:"role"`
	Content          any              `json:"content"`
	ReasoningContent *string          `json:"reasoning_content,omitempty"`
	ReasoningDetails json.RawMessage  `json:"reasoning_details,omitempty"`
	Name             string           `json:"name,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
	ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
}

func (p *openAIProvider) Complete(ctx context.Context, input Request, onText StreamCallback) (Response, error) {
	capability := p.ThinkingCapability(input.Model)
	// Official OpenAI reasoning models reject temperature when thinking is
	// supported; other models keep the provider default from Request.
	return completeChatCompletions(ctx, p.wire(), capability, !capability.Supported, input, onText)
}

func openAIContent(message Message) any {
	if len(message.Images) == 0 {
		return message.Content
	}
	parts := make([]map[string]any, 0, len(message.Images)+1)
	if message.Content != "" {
		parts = append(parts, map[string]any{"type": "text", "text": message.Content})
	}
	for _, image := range message.Images {
		dataURL := "data:" + image.MediaType + ";base64," + base64.StdEncoding.EncodeToString(image.Data)
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": dataURL},
		})
	}
	return parts
}

func parseOpenAIStream(reader io.Reader, onText StreamCallback) (Response, error) {
	result := Message{Role: "assistant"}
	var usage *Usage
	type partialCall struct{ id, name, arguments string }
	partials := map[int]*partialCall{}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var event struct {
			Usage *Usage `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error,omitempty"`
			Choices []struct {
				Delta struct {
					Content          string           `json:"content"`
					ReasoningContent string           `json:"reasoning_content"`
					Reasoning        string           `json:"reasoning"`
					ReasoningDetails json.RawMessage  `json:"reasoning_details"`
					ToolCalls        []openAIToolCall `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return Response{}, fmt.Errorf("decode provider stream: %w", err)
		}
		if event.Usage != nil {
			usage = event.Usage
		}
		if event.Error != nil {
			return Response{}, errors.New(event.Error.Message)
		}
		for _, choice := range event.Choices {
			reasoning := choice.Delta.ReasoningContent
			if reasoning == "" {
				reasoning = choice.Delta.Reasoning
			}
			if reasoning != "" && onText != nil {
				onText(StreamEvent{Kind: StreamThinking, Text: reasoning})
			}
			result.Thinking += reasoning
			if len(choice.Delta.ReasoningDetails) > 0 {
				result.ReasoningDetails = append(json.RawMessage(nil), choice.Delta.ReasoningDetails...)
			}
			if choice.Delta.Content != "" {
				result.Content += choice.Delta.Content
				if onText != nil {
					onText(StreamEvent{Kind: StreamOutput, Text: choice.Delta.Content})
				}
			}
			for _, delta := range choice.Delta.ToolCalls {
				part := partials[delta.Index]
				if part == nil {
					part = &partialCall{}
					partials[delta.Index] = part
				}
				if delta.ID != "" {
					part.id = delta.ID
				}
				part.name += delta.Function.Name
				part.arguments += delta.Function.Arguments
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return Response{}, err
	}
	for i := 0; i < len(partials); i++ {
		part := partials[i]
		if part == nil {
			continue
		}
		arguments := json.RawMessage(part.arguments)
		if len(arguments) == 0 {
			arguments = json.RawMessage(`{}`)
		}
		result.ToolCalls = append(result.ToolCalls, ToolCall{ID: part.id, Name: part.name, Arguments: arguments})
	}
	return Response{Message: result, Usage: usage}, nil
}
