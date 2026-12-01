package config

import (
	"fmt"
	"strings"
)

type Provider struct {
	Name       string `toml:"name"`
	Model      string `toml:"model"`
	BaseURL    string `toml:"base_url"`
	APIKeyEnv  string `toml:"api_key_env"`
	APIKeyPath string `toml:"api_key_path"`
	Thinking   string `toml:"thinking"`
}

// ModelOverride is a provider-specific model selection for background tasks
// (memory digest, proactive decider). It never holds credentials or base URLs
// at this section root: those always come from the resolved provider's own
// [provider]/[providers.*] entry. Empty fields fall back to the chat's own
// provider, model, and thinking respectively.
type ModelOverride struct {
	Provider string `toml:"provider"`
	Model    string `toml:"model"`
	Thinking string `toml:"thinking"`
}

// misplacedProviderHint explains where model/thinking/base_url and
// credentials belong when a dotted key puts them outside provider settings.
// It reports ok=false for keys that are not provider fields in the wrong place.
func misplacedProviderHint(key string) (hint string, ok bool) {
	providerFields := map[string]bool{
		"model": true, "thinking": true, "base_url": true,
		"api_key_env": true, "api_key_path": true, "name": true,
	}
	// Top-level fields without a section: model/thinking/... belong under
	// [provider] or [providers.<name>].
	if providerFields[key] {
		return "model, thinking, base_url and credentials belong under [provider] or [providers.<name>], not at the document root", true
	}
	// Bare [providers] without a name.
	if key == "providers" || strings.HasPrefix(key, "providers.") {
		if _, _, pok := ParseProvidersKey(key); !pok {
			return "use providers.<name>.model/thinking/base_url/api_key_env/api_key_path with a concrete provider name", true
		}
		return "", false
	}
	// MCP tables are dynamic like providers; unknown mcp.* keys are reported
	// as unknown MCP keys, never as misplaced provider fields.
	if key == "mcp" || strings.HasPrefix(key, "mcp.") {
		return "", false
	}
	// Provider fields nested under non-provider sections.
	if i := strings.Index(key, "."); i > 0 {
		section, field := key[:i], key[i+1:]
		// Allow the canonical provider tables and the new override tables.
		if section == "provider" || section == "providers" {
			return "", false
		}
		if (section == "memory" || section == "proactive") &&
			strings.HasPrefix(field, "override.") {
			return "", false
		}
		if providerFields[field] ||
			strings.HasSuffix(field, ".model") || strings.HasSuffix(field, ".thinking") ||
			strings.HasSuffix(field, ".base_url") || strings.HasSuffix(field, ".api_key_env") ||
			strings.HasSuffix(field, ".api_key_path") {
			return "model, thinking, base_url and credentials belong under [provider] or [providers.<name>]; background tasks use [memory.override]/[proactive.override] with provider/model/thinking", true
		}
		// memory.thinking / proactive.base_url style: field without override prefix.
		if (section == "memory" || section == "proactive") && providerFields[strings.TrimPrefix(field, "override.")] {
			return "use [memory.override]/[proactive.override] with provider/model/thinking; base URL and credentials follow the resolved provider entry", true
		}
	}
	return "", false
}

// ProviderByName only permits providers configured by the operator.
func (c Config) ProviderByName(name string) (Provider, bool) {
	if name == c.Provider.Name {
		return c.Provider, true
	}
	p, ok := c.Providers[name]
	p.Name = name
	return p, ok
}

// ValidProviderAdapter reports whether name selects a supported LLM adapter.
func ValidProviderAdapter(name string) bool {
	switch name {
	case "ollama", "openai", "opencode-go", "chatgpt":
		return true
	}
	return false
}

// validProviderField reports whether field is a settable providers.* field.
// The table name selects the adapter, so providers.<name>.name is rejected;
// use the table name itself.
func validProviderField(field string) bool {
	switch field {
	case "model", "base_url", "api_key_env", "api_key_path", "thinking":
		return true
	}
	return false
}

// ParseProvidersKey splits providers.<name>.<field> into its parts.
// It returns ok=false for non-providers keys. Provider names never contain
// dots, so the last dot separates the field.
func ParseProvidersKey(key string) (provider, field string, ok bool) {
	if !strings.HasPrefix(key, "providers.") {
		return "", "", false
	}
	rest := strings.TrimPrefix(key, "providers.")
	i := strings.LastIndex(rest, ".")
	if i <= 0 || i == len(rest)-1 {
		return "", "", false
	}
	provider, field = rest[:i], rest[i+1:]
	if provider == "" || field == "" || strings.Contains(provider, ".") {
		return "", "", false
	}
	return provider, field, true
}

func normalizeProvider(p *Provider, dir string) error {
	if !ValidProviderAdapter(p.Name) {
		return fmt.Errorf("unknown provider %q", p.Name)
	}
	if p.Model == "" {
		return fmt.Errorf("provider.model is required")
	}
	if err := normalizeThinking(p); err != nil {
		return err
	}
	if p.APIKeyPath != "" {
		if p.APIKeyEnv != "" {
			return fmt.Errorf("provider.api_key_env and provider.api_key_path are mutually exclusive")
		}
		path, err := absolute(p.APIKeyPath, dir)
		if err != nil {
			return err
		}
		p.APIKeyPath = path
	} else if p.APIKeyEnv == "" {
		switch p.Name {
		case "openai":
			p.APIKeyEnv = "OPENAI_API_KEY"
		case "opencode-go":
			p.APIKeyEnv = "OPENCODE_GO_API_KEY"
		}
	}
	if p.Name == "chatgpt" && (p.APIKeyEnv != "" || p.APIKeyPath != "") {
		return fmt.Errorf("provider chatgpt uses ChatGPT OAuth (q-agent login chatgpt); clear api_key_env and api_key_path")
	}
	return nil
}

// normalizeThinking validates the shared thinking selector without per-model
// catalog metadata. Empty (auto) omits effort; "auto"/"default" are normalized
// to empty for backward compatibility. Client-only ultra/persistent/custom are
// rejected in v1, and any other value must be in the known cross-provider set.
// Per-model strict validation (known catalog) happens at /think time and at
// request time in Complete, where the exact account snapshot is available.
func normalizeThinking(p *Provider) error {
	raw := strings.TrimSpace(p.Thinking)
	if raw == "" {
		p.Thinking = ""
		return nil
	}
	norm := strings.ToLower(raw)
	if norm == "auto" || norm == "default" {
		p.Thinking = ""
		return nil
	}
	switch norm {
	case "ultra", "persistent", "custom":
		return fmt.Errorf("provider.thinking %q is not sendable in v1 (client-only)", p.Thinking)
	case "off", "on", "none", "minimal", "low", "medium", "high", "xhigh", "max":
		p.Thinking = norm
		return nil
	}
	return fmt.Errorf("unknown thinking level %q", p.Thinking)
}

// migrateLegacyModelOverride folds the deprecated flat model string at a
// section root into its provider-specific override table. When both are set
// the file is rejected so the operator resolves the conflict explicitly.
func migrateLegacyModelOverride(section string, legacy *string, override *ModelOverride, c Config) error {
	if strings.TrimSpace(*legacy) == "" {
		return nil
	}
	if override.Provider != "" || override.Model != "" || override.Thinking != "" {
		return fmt.Errorf("%s.model and %s.override cannot both be set; use %s.override.provider/model/thinking", section, section, section)
	}
	override.Model = *legacy
	*legacy = ""
	_ = c
	return nil
}

// validateModelOverride checks a background-task override. Empty means "use
// the chat's own settings". A named provider must already be configured
// (default [provider] or an extra [providers.*]); base URL and credentials
// always follow that provider entry and are never set here.
func validateModelOverride(label string, o *ModelOverride, c Config) error {
	if o.Provider == "" && o.Model == "" && o.Thinking == "" {
		return nil
	}
	if o.Provider != "" {
		if _, ok := c.ProviderByName(o.Provider); !ok {
			return fmt.Errorf("invalid %s.provider %q: provider is not configured (default [provider] or [providers.*])", label, o.Provider)
		}
	}
	if o.Model != "" {
		if len(o.Model) > 256 || strings.TrimSpace(o.Model) != o.Model {
			return fmt.Errorf("invalid %s.model %q: want 1-256 chars without surrounding whitespace", label, o.Model)
		}
		for _, r := range o.Model {
			if r < 0x20 || r == 0x7f {
				return fmt.Errorf("invalid %s.model %q: must not contain control characters", label, o.Model)
			}
		}
	}
	raw := strings.TrimSpace(o.Thinking)
	if raw == "" {
		o.Thinking = ""
		return nil
	}
	norm := strings.ToLower(raw)
	if norm == "auto" || norm == "default" {
		o.Thinking = ""
		return nil
	}
	switch norm {
	case "ultra", "persistent", "custom":
		return fmt.Errorf("%s.thinking %q is not sendable in v1 (client-only)", label, o.Thinking)
	case "off", "on", "none", "minimal", "low", "medium", "high", "xhigh", "max":
		o.Thinking = norm
		return nil
	}
	return fmt.Errorf("unknown thinking level %q", o.Thinking)
}

// ResolveModelOverride applies a provider-specific background-task override.
// Empty override fields fall back to the chat's own provider, model, and
// thinking. Base URL and credentials always follow the resolved provider's
// [provider]/[providers.*] entry.
func (c Config) ResolveModelOverride(o ModelOverride, provider, model, thinking string) (string, string, string) {
	if o.Provider != "" {
		provider = o.Provider
	}
	if o.Model != "" {
		model = o.Model
	}
	if o.Thinking != "" {
		thinking = o.Thinking
	}
	return provider, model, thinking
}

func normalizeProviders(c *Config, dir string) error {
	if err := normalizeProvider(&c.Provider, dir); err != nil {
		return err
	}
	for name, provider := range c.Providers {
		if name == c.Provider.Name {
			return fmt.Errorf("providers.%s duplicates the default provider", name)
		}
		if provider.Name != "" && provider.Name != name {
			return fmt.Errorf("providers.%s.name must match its table name", name)
		}
		provider.Name = name
		if err := normalizeProvider(&provider, dir); err != nil {
			return fmt.Errorf("providers.%s: %w", name, err)
		}
		c.Providers[name] = provider
	}
	return nil
}
