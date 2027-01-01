package llm

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// ImageCapabilities shares only advertised image support between the model
// selector and new per-task providers created by one service configuration.
type ImageCapabilities struct {
	mu     sync.RWMutex
	models map[string]map[string]bool
}

func (c *ImageCapabilities) replace(provider, endpoint string, models map[string]bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.models == nil {
		c.models = map[string]map[string]bool{}
	}
	c.models[provider+" "+endpoint] = models
}
func (c *ImageCapabilities) lookup(provider, endpoint, model string) (bool, bool) {
	if c == nil {
		return false, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	supported, known := c.models[provider+" "+endpoint][model]
	return supported, known
}

func advertisedImageInput(raw json.RawMessage) (bool, bool) {
	var modes []string
	if json.Unmarshal(raw, &modes) != nil || modes == nil {
		return false, false
	}
	return containsImageMode(modes), true
}

// containsImageMode accepts both bare modality tokens ("image", as used by
// Models.dev and OpenRouter-style catalogs) and MIME-typed tokens
// ("image/jpeg", as used by the OpenCode Go /models endpoint). Matching is
// case-insensitive.
func containsImageMode(modes []string) bool {
	for _, mode := range modes {
		mode = strings.ToLower(strings.TrimSpace(mode))
		if mode == "image" || strings.HasPrefix(mode, "image/") {
			return true
		}
	}
	return false
}

// Prefer explicit model metadata. Fall back conservatively for adapters
// without modality discovery, without an extra network request.
var openAIVision = regexp.MustCompile(`^(gpt-4o(-mini)?|gpt-4\.1(-(mini|nano))?|gpt-4-turbo|gpt-5(\.[0-9]+)?(-(mini|nano|pro|codex|chat-latest|luna|sol|terra))?|gpt-6-astra|o1(-pro)?|o3(-pro)?|o4-mini)(-[0-9]{4}-[0-9]{2}-[0-9]{2})?$`)

func SupportsImageInput(p Provider, model string) bool {
	switch x := p.(type) {
	case *ollamaProvider:
		if yes, ok := x.vision.lookup(x.Name(), x.baseURL, model); ok {
			return yes
		}
	case *openAIProvider:
		if yes, ok := x.vision.lookup(x.Name(), x.baseURL, model); ok {
			return yes
		}
	case *openCodeGoProvider:
		if yes, ok := x.vision.lookup(x.Name(), x.baseURL, model); ok {
			return yes
		}
	}
	if catalog, ok := p.(interface {
		CachedCatalog() (CodexCatalogSnapshot, bool)
	}); ok {
		if snap, found := catalog.CachedCatalog(); found {
			for _, entry := range snap.Entries {
				if entry.Slug != model && !slices.Contains(entry.Aliases, model) {
					continue
				}
				if len(entry.InputModalities) > 0 {
					yes, _ := advertisedImageInput(entry.InputModalities)
					return yes
				}
				break
			}
		}
	}
	switch p.Name() {
	case "chatgpt", "openai":
		return openAIVision.MatchString(model)
	case "opencode-go":
		return slices.Contains([]string{"deepseek-v4-flash-vision-exp", "kimi-k2.5", "qwen3.5-plus", "qwen3.6-plus", "mimo-v2-omni", "gpt-5.6-luna", "muse-ember-1.1", "muse-spark-1.2-contributor", "muse-spark-1.3-contributor"}, model)
	case "ollama":
		name, tag, _ := strings.Cut(strings.ToLower(model), ":")
		if name == "gemma3" {
			return strings.HasPrefix(tag, "4b") || strings.HasPrefix(tag, "12b") || strings.HasPrefix(tag, "27b")
		}
		return slices.Contains([]string{"llava", "llava-llama3", "llava-phi3", "llama3.2-vision", "qwen2.5vl", "qwen3-vl", "minicpm-v", "moondream"}, name)
	}
	return false
}
