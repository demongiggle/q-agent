package llm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

const openCodeGoBaseURL = "https://opencode.ai/zen/go/v1"

const (
	openCodeGoChatRoute      = "chat/completions"
	openCodeGoMessagesRoute  = "messages"
	openCodeGoResponsesRoute = "responses"
)

// openCodeGoModelRoutes is the built-in fallback route table for models
// whose wire protocol was verified against the live endpoint. A Models()
// refresh supersedes it per model (see openCodeGoModelInfo.Route), so new
// or re-routed models do not require a q-agent release.
var openCodeGoModelRoutes = map[string]string{
	"gpt-5.6-luna":               openCodeGoResponsesRoute,
	"grok-4.6":                   openCodeGoResponsesRoute,
	"minimax-m2.5":               openCodeGoMessagesRoute,
	"minimax-m2.7":               openCodeGoMessagesRoute,
	"minimax-m3":                 openCodeGoMessagesRoute,
	"muse-ember-1.1":             openCodeGoResponsesRoute,
	"muse-spark-1.2-contributor": openCodeGoResponsesRoute,
	"muse-spark-1.3-contributor": openCodeGoResponsesRoute,
	"qwen3.5-plus":               openCodeGoMessagesRoute,
	"qwen3.6-plus":               openCodeGoMessagesRoute,
	"qwen3.7-max":                openCodeGoMessagesRoute,
	"qwen3.7-plus":               openCodeGoMessagesRoute,
	"qwen3.8-flash":              openCodeGoMessagesRoute,
	"qwen3.8-max":                openCodeGoMessagesRoute,
}

func init() { Register("opencode-go", newOpenCodeGo) }

// openCodeGoModelInfo is the per-model metadata the OpenCode Go endpoint
// itself publishes from GET /models: wire route, input modalities, context
// limit, and reasoning controls. q-agent consumes it for routing, vision
// gating, thinking capability, and context windows instead of treating
// OpenCode Go as an OpenAI-compatible endpoint with an OpenAI model list.
type openCodeGoModelInfo struct {
	// Route is a normalized internal route constant, or the raw
	// recommended_api value when q-agent has no adapter for it.
	Route        string
	Type         string
	Context      int
	Effort       []string
	EffortToggle bool
	VisionKnown  bool
	Vision       bool
}

// OpenCodeGoCatalogStore is shared across provider instances created by one
// service configuration (like ImageCapabilities) so metadata learned by a
// model-picker Models() call is visible to later per-task instances.
type OpenCodeGoCatalogStore struct {
	mu         sync.RWMutex
	byEndpoint map[string]map[string]openCodeGoModelInfo
}

func NewOpenCodeGoCatalogStore() *OpenCodeGoCatalogStore {
	return &OpenCodeGoCatalogStore{byEndpoint: map[string]map[string]openCodeGoModelInfo{}}
}

func (s *OpenCodeGoCatalogStore) get(endpoint, model string) (openCodeGoModelInfo, bool) {
	if s == nil {
		return openCodeGoModelInfo{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	info, ok := s.byEndpoint[endpoint][model]
	return info, ok
}

func (s *OpenCodeGoCatalogStore) replace(endpoint string, models map[string]openCodeGoModelInfo) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byEndpoint == nil {
		s.byEndpoint = map[string]map[string]openCodeGoModelInfo{}
	}
	s.byEndpoint[endpoint] = models
}

// openCodeGoProvider is the standalone OpenCode Go adapter. It speaks three
// wire protocols (Chat Completions, Responses, Anthropic Messages) chosen
// per model, and derives model information from the endpoint's own /models
// catalog. It intentionally does not reuse openAIProvider.
type openCodeGoProvider struct {
	vision    *ImageCapabilities
	catalog   *OpenCodeGoCatalogStore
	modelMeta *ProviderModelMeta
	baseURL   string
	apiKey    string
	client    HTTPDoer
	sessionID string
}

func newOpenCodeGo(config Config) (Provider, error) {
	sessionID, err := newOpenCodeSessionID()
	if err != nil {
		return nil, fmt.Errorf("create OpenCode Go session ID: %w", err)
	}
	baseURL := strings.TrimRight(config.BaseURL, "/")
	if baseURL == "" {
		baseURL = openCodeGoBaseURL
	}
	catalog := config.OpenCodeGoCatalog
	if catalog == nil {
		catalog = NewOpenCodeGoCatalogStore()
	}
	return &openCodeGoProvider{
		vision:    config.ImageCapabilities,
		catalog:   catalog,
		modelMeta: config.ModelMeta,
		baseURL:   baseURL,
		apiKey:    config.APIKey,
		client:    httpClient(config),
		sessionID: sessionID,
	}, nil
}

func (p *openCodeGoProvider) Name() string { return "opencode-go" }

func (p *openCodeGoProvider) wire() wireEndpoint {
	return wireEndpoint{baseURL: p.baseURL, apiKey: p.apiKey, client: p.client, userAgent: "q-agent", sessionID: p.sessionID}
}

// SessionIdentity preserves the non-secret routing identity used by OpenCode Go.
func (p *openCodeGoProvider) SessionIdentity() string { return p.sessionID }

func (p *openCodeGoProvider) RestoreSessionIdentity(id string) error {
	if id == "" {
		return nil
	}
	data, err := hex.DecodeString(strings.ReplaceAll(id, "-", ""))
	if err != nil || len(data) != 16 || len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		return fmt.Errorf("invalid provider session identity")
	}
	p.sessionID = id
	return nil
}

// IsOfficialOpenCodeGoEndpoint reports whether baseURL selects OpenCode Go's
// built-in endpoint. An empty URL means the built-in endpoint will be used.
func IsOfficialOpenCodeGoEndpoint(baseURL string) bool {
	baseURL = strings.TrimRight(baseURL, "/")
	return baseURL == "" || baseURL == openCodeGoBaseURL
}

func normalizeOpenCodeGoRoute(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "responses":
		return openCodeGoResponsesRoute
	case "messages":
		return openCodeGoMessagesRoute
	case "chat-completions", "chat/completions":
		return openCodeGoChatRoute
	default:
		return raw
	}
}

func (p *openCodeGoProvider) modelInfo(model string) (openCodeGoModelInfo, bool) {
	return p.catalog.get(p.baseURL, model)
}

// routeFor resolves the wire protocol for a model: endpoint-published
// metadata first, then the verified built-in table, then Chat Completions.
func (p *openCodeGoProvider) routeFor(model string) string {
	if info, ok := p.modelInfo(model); ok && info.Route != "" {
		return info.Route
	}
	if route, ok := openCodeGoModelRoutes[model]; ok {
		return route
	}
	return openCodeGoChatRoute
}

func (p *openCodeGoProvider) ValidateModel(model string) error {
	info, ok := p.modelInfo(model)
	if !ok {
		return nil
	}
	if info.Type != "" && info.Type != "chat" {
		return fmt.Errorf("opencode-go model %q has unsupported type %q", model, info.Type)
	}
	switch info.Route {
	case "", openCodeGoChatRoute, openCodeGoMessagesRoute, openCodeGoResponsesRoute:
		return nil
	default:
		return fmt.Errorf("opencode-go model %q uses unsupported api %q", model, info.Route)
	}
}

// Models lists models from the endpoint's own catalog and refreshes the
// shared stores for routes, vision, thinking, and context windows.
func (p *openCodeGoProvider) Models(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	p.wire().applyBearerHeaders(req)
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
			ID             string                     `json:"id"`
			Type           string                     `json:"type"`
			RecommendedAPI string                     `json:"recommended_api"`
			API            map[string]json.RawMessage `json:"api"`
			Modalities     struct {
				Input []string `json:"input"`
			} `json:"modalities"`
			Limit struct {
				Context int `json:"context"`
			} `json:"limit"`
			Capabilities struct {
				Reasoning struct {
					Supported bool     `json:"supported"`
					Effort    []string `json:"effort"`
					Toggle    bool     `json:"toggle"`
				} `json:"reasoning"`
			} `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode opencode-go models: %w", err)
	}
	models := make([]string, 0, len(payload.Data))
	vision := map[string]bool{}
	infos := make(map[string]openCodeGoModelInfo, len(payload.Data))
	for _, model := range payload.Data {
		if model.ID == "" {
			continue
		}
		models = append(models, model.ID)
		info := openCodeGoModelInfo{
			Type:    model.Type,
			Context: model.Limit.Context,
		}
		info.Route = normalizeOpenCodeGoRoute(model.RecommendedAPI)
		if info.Route == "" {
			for _, candidate := range []string{"responses", "messages", "chat-completions"} {
				if _, ok := model.API[candidate]; ok {
					info.Route = normalizeOpenCodeGoRoute(candidate)
					break
				}
			}
		}
		if model.Modalities.Input != nil {
			info.VisionKnown = true
			info.Vision = containsImageMode(model.Modalities.Input)
			vision[model.ID] = info.Vision
		}
		if model.Capabilities.Reasoning.Supported || len(model.Capabilities.Reasoning.Effort) > 0 || model.Capabilities.Reasoning.Toggle {
			for _, raw := range model.Capabilities.Reasoning.Effort {
				if choice, ok := normalizeThinkingChoice(raw); ok {
					info.Effort = appendUnique(info.Effort, choice)
				}
			}
			info.EffortToggle = model.Capabilities.Reasoning.Toggle
		}
		infos[model.ID] = info
	}
	p.catalog.replace(p.baseURL, infos)
	p.vision.replace(p.Name(), p.baseURL, vision)
	return models, nil
}

func (p *openCodeGoProvider) Complete(ctx context.Context, input Request, onText StreamCallback) (Response, error) {
	switch route := p.routeFor(input.Model); route {
	case openCodeGoResponsesRoute:
		return completeResponses(ctx, p.wire(), p.ThinkingCapability(input.Model), input, onText)
	case openCodeGoMessagesRoute:
		return completeAnthropicMessages(ctx, p.wire(), input, onText)
	case openCodeGoChatRoute:
		return completeChatCompletions(ctx, p.wire(), p.ThinkingCapability(input.Model), true, input, onText)
	default:
		return Response{}, fmt.Errorf("opencode-go model %q uses unsupported api %q", input.Model, route)
	}
}

func (p *openCodeGoProvider) ThinkingCapability(model string) ThinkingCapability {
	none := ThinkingCapability{RequestFormat: ThinkingRequestNone, ReplayFormat: ThinkingReplayNone}
	if p.baseURL == openCodeGoBaseURL {
		if capability, ok := openCodeGoThinkingCatalog[model]; ok {
			if p.modelMeta != nil && p.modelMeta.Provider == "opencode-go" {
				capability = syncedOpenCodeGoCapability(capability, p.modelMeta.Models[model])
			}
			capability.Levels = append([]string(nil), capability.Levels...)
			return capability
		}
	}
	// Models without a verified built-in adapter derive their capability
	// from endpoint-published metadata (preferred) or the Models.dev
	// snapshot. The wire format follows the model's route; the Messages
	// encoder sends no thinking fields, so it stays unsupported here.
	route := p.routeFor(model)
	if route != openCodeGoResponsesRoute && route != openCodeGoChatRoute {
		return none
	}
	var effort []string
	toggle := false
	if info, ok := p.modelInfo(model); ok {
		effort, toggle = info.Effort, info.EffortToggle
	} else if p.modelMeta != nil && p.modelMeta.Provider == "opencode-go" {
		options := p.modelMeta.Models[model]
		effort, toggle = options.Effort, options.Toggle
	}
	if route == openCodeGoResponsesRoute {
		if len(effort) == 0 {
			return none
		}
		return derivedOpenCodeGoCapability(effort, ThinkingRequestResponsesReasoning, ThinkingReplayReasoningDetails)
	}
	if len(effort) > 0 {
		return derivedOpenCodeGoCapability(effort, ThinkingRequestReasoningEffort, ThinkingReplayNone)
	}
	if toggle {
		return ThinkingCapability{
			Supported: true, Adjustable: true, Levels: []string{"off", "on"}, Default: "on",
			RequestFormat: ThinkingRequestObject, ReplayFormat: ThinkingReplayNone,
		}
	}
	return none
}

func derivedOpenCodeGoCapability(levels []string, requestFormat, replayFormat string) ThinkingCapability {
	levels = append([]string(nil), levels...)
	capability := ThinkingCapability{
		Supported:     true,
		Adjustable:    len(levels) > 1,
		AlwaysOn:      len(levels) == 1,
		Levels:        levels,
		RequestFormat: requestFormat,
		ReplayFormat:  replayFormat,
	}
	if capability.AlwaysOn {
		capability.Default = levels[0]
	}
	return capability
}

func syncedOpenCodeGoCapability(adapter ThinkingCapability, options ProviderModelOptions) ThinkingCapability {
	var choices []string
	if adapter.RequestFormat == ThinkingRequestObject {
		if options.Toggle {
			choices = []string{"off", "on"}
		}
	} else {
		choices = append([]string(nil), options.Effort...)
	}
	if len(choices) == 0 {
		adapter.Levels = nil
		adapter.Default = ""
		adapter.Adjustable = false
		if adapter.AlwaysOn {
			// The model remains a fixed reasoning model, but no selector value is
			// inferred when Models.dev lists no caller-controlled option.
			adapter.Supported = true
		} else {
			adapter.Supported = false
			adapter.AlwaysOn = false
		}
		return adapter
	}
	adapter.Levels = choices
	adapter.Supported = true
	adapter.AlwaysOn = len(choices) == 1
	adapter.Adjustable = len(choices) > 1
	if containsThinkingChoice(choices, adapter.Default) {
		return adapter
	}
	if adapter.AlwaysOn {
		adapter.Default = choices[0]
	} else {
		adapter.Default = ""
	}
	return adapter
}

func containsThinkingChoice(choices []string, choice string) bool {
	for _, candidate := range choices {
		if candidate == choice {
			return true
		}
	}
	return false
}

func (p *openCodeGoProvider) ContextWindow(_ context.Context, model string) (int, error) {
	if info, ok := p.modelInfo(model); ok && info.Context > 0 {
		return info.Context, nil
	}
	// A custom endpoint may impose different limits even for familiar model IDs.
	if p.baseURL != openCodeGoBaseURL {
		return 0, nil
	}
	return embeddedContextWindow("opencode-go", model)
}

func newOpenCodeSessionID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", fmt.Errorf("create OpenCode Go session ID: %w", err)
	}
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	hexID := hex.EncodeToString(id[:])
	return hexID[0:8] + "-" + hexID[8:12] + "-" + hexID[12:16] + "-" + hexID[16:20] + "-" + hexID[20:32], nil
}
