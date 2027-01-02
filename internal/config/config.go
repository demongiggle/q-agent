package config

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// DefaultPath is the configuration file used when --config is omitted.
const DefaultPath = "~/.config/q-agent/config.toml"

// Speech is an opt-in grant for one Telegram requester and thread.
type Speech struct {
	WhisperModel    string `toml:"whisper_model"`
	PiperModel      string `toml:"piper_model"`
	PiperSampleRate int    `toml:"piper_sample_rate"`
	Provider        string `toml:"provider"`
	ChatID          int64  `toml:"chat_id"`
	UserID          int64  `toml:"user_id"`
	TopicID         int64  `toml:"topic_id"`
}

func (s Speech) Valid() bool {
	if (s.WhisperModel != "" && !filepath.IsAbs(s.WhisperModel)) || (s.PiperModel != "" && !filepath.IsAbs(s.PiperModel)) ||
		(s.PiperSampleRate != 0 && (s.PiperSampleRate < 8000 || s.PiperSampleRate > 48000)) {
		return false
	}
	return (s.Provider == "openai" || s.Provider == "offline" && (s.WhisperModel != "" || s.PiperModel != "")) && s.UserID > 0 && s.ChatID != 0 && (s.ChatID < 0 || s.ChatID == s.UserID) && s.TopicID >= 0
}

// ImageGeneration binds a specific paid model to one Telegram requester and thread.
type ImageGeneration struct {
	Provider string `toml:"provider"`
	Model    string `toml:"model"`
	ChatID   int64  `toml:"chat_id"`
	UserID   int64  `toml:"user_id"`
	TopicID  int64  `toml:"topic_id"`
}

func (g ImageGeneration) Valid() bool {
	return g.Provider == "openai" && (g.Model == "gpt-image-1.5" || g.Model == "gpt-image-1-mini" || g.Model == "gpt-image-1") &&
		g.UserID > 0 && g.ChatID != 0 && (g.ChatID < 0 || g.ChatID == g.UserID) && g.TopicID >= 0
}

type Config struct {
	ImageGeneration ImageGeneration         `toml:"image_generation"`
	Speech          Speech                  `toml:"speech"`
	HTTPAPI         map[string]HTTPEndpoint `toml:"http_api"`
	StateDir        string                  `toml:"state_dir"`
	Provider        Provider                `toml:"provider"`
	Providers       map[string]Provider     `toml:"providers"`
	Telegram        Telegram                `toml:"telegram"`
	Sandbox         Sandbox                 `toml:"sandbox"`
	Limits          Limits                  `toml:"limits"`
	Memory          Memory                  `toml:"memory"`
	Proactive       Proactive               `toml:"proactive"`
	Learning        Learning                `toml:"learning"`
	ChatGPT         ChatGPT                 `toml:"chatgpt"`
	MCP             MCP                     `toml:"mcp"`
}

// ChatGPT holds the console-only ChatGPT OAuth settings. OAuthPath points at
// the JSON file written by `q-agent login chatgpt`. Empty means the default
// ~/.config/q-agent/chatgpt-oauth.json. HostPath persists the stable
// ext_agent_host_id (urn:uuid:...); empty means the default
// ~/.config/q-agent/chatgpt-host-id. Neither field ever holds a secret itself.
type ChatGPT struct {
	Transport string `toml:"transport"`
	OAuthPath string `toml:"oauth_path"`
	HostPath  string `toml:"host_path"`
}
type Telegram struct {
	TokenEnv      string  `toml:"token_env"`
	TokenPath     string  `toml:"token_path"`
	AllowedUsers  []int64 `toml:"allowed_users"`
	AllowedGroups []int64 `toml:"allowed_groups"`
	AdminUsers    []int64 `toml:"admin_user_ids"`
	// Deprecated: accepted on load and migrated to AllowedUsers/AllowedGroups.
	// New configurations must use allowed_users and allowed_groups.
	ApprovedUsers []int64 `toml:"approved_user_ids"`
	ApprovedChats []int64 `toml:"approved_chat_ids"`
}
type Sandbox struct {
	Enabled    bool   `toml:"enabled"`
	BaseImage  string `toml:"base_image"`
	Worker     string `toml:"worker"`
	Bubblewrap string `toml:"bubblewrap"`
	NewUIDMap  string `toml:"newuidmap"`
	NewGIDMap  string `toml:"newgidmap"`
	MMdebstrap string `toml:"mmdebstrap"`
}

// DiscoveryMode also reads the original TOML boolean setting.
type DiscoveryMode string

func (m *DiscoveryMode) UnmarshalText(raw []byte) error {
	switch string(raw) {
	case "auto", "always", "never":
		*m = DiscoveryMode(raw)
	case "true":
		*m = "always"
	case "false":
		*m = "never"
	default:
		return fmt.Errorf("limits.tool_discovery must be auto, always or never")
	}
	return nil
}

type Limits struct {
	ToolDiscovery          DiscoveryMode `toml:"tool_discovery"`
	MaxSteps               int           `toml:"max_steps"`
	MaxConcurrent          int           `toml:"max_concurrent"`
	TaskTimeout            string        `toml:"task_timeout"`
	InteractiveTaskTimeout string        `toml:"interactive_task_timeout"`
	ShellTimeout           string        `toml:"shell_timeout"`
	// How long to wait for an extend/kill reply after a shell timeout prompt.
	// Empty defaults to 90s. Must parse as a positive duration when set.
	ShellPromptTimeout string `toml:"shell_prompt_timeout"`
	// How many user-approved extensions a single shell call may take.
	// Values <=0 default to 2.
	ShellMaxExtends int `toml:"shell_max_extends"`
}

// Memory configures the nightly long-term memory digest. The sweep distills
// each chat/group's day into workspace-scoped notes shared by its topics.
// Timezone empty means server-local midnight. MaxBytes caps persisted note
// text; MaxContextBytes caps the complete injected message; MaxPendingBytes
// caps the encoded source journal independently of bounded prompt history.
type Memory struct {
	Enabled         bool   `toml:"enabled"`
	Timezone        string `toml:"timezone"`
	DigestAt        string `toml:"digest_at"`
	MaxBytes        int    `toml:"max_bytes"`
	MaxContextBytes int    `toml:"max_context_bytes"`
	MaxPendingBytes int    `toml:"max_pending_bytes"`
	// Deprecated: flat model override at the section root. Use Override
	// (provider-specific) instead; e.g. [memory.override] with
	// provider/model/thinking. When both are set the file is rejected.
	Model string `toml:"model"`
	// Override selects the provider-specific model used for the digest.
	// Empty provider/model/thinking each fall back to the chat's own
	// provider, model, and thinking. Base URL and credentials always follow
	// the resolved provider's [provider]/[providers.*] entry.
	Override ModelOverride `toml:"override"`
}

// Proactive configures the opt-out companion check-in sweep. Enabled by
// default; Enabled=false is the single-flag kill switch (no goroutine, no
// background LLM/history reads, no queue writes). ActiveTime is the daily
// wall-clock window (HH:MM-HH:MM) the companion may wake in; Timezone empty
// means server-local time. Wake-ups inside the window are randomized.
//
// RecentWindow bounds the live-chat tap buffer the sweep reads in addition to
// addressed history+memory. Every human group message inside the window is
// kept (even without a mention) so the decider sees real chatter; messages
// older than the window expire and processed messages are consumed after a
// terminal sweep, so disk stays bounded. RecentMaxMessages/RecentMaxBytes cap
// each chat; oldest taps are evicted first.
type Proactive struct {
	Enabled            bool   `toml:"enabled"`
	Timezone           string `toml:"timezone"`
	ActiveTime         string `toml:"active_time"`
	MaxPerDay          int    `toml:"max_per_day"`
	Cooldown           string `toml:"cooldown"`
	SkipRecentActivity string `toml:"skip_recent_activity"`
	// Deprecated: flat model override at the section root. Use Override
	// (provider-specific) instead; e.g. [proactive.override] with
	// provider/model/thinking. When both are set the file is rejected.
	Model string `toml:"model"`
	// Override selects the provider-specific model used for the companion
	// decider. Empty provider/model/thinking each fall back to the chat's
	// own provider, model, and thinking. Base URL and credentials always
	// follow the resolved provider's [provider]/[providers.*] entry.
	Override          ModelOverride `toml:"override"`
	Kinds             []string      `toml:"kinds"`
	GroupPolicy       string        `toml:"group_policy"`
	RecentWindow      string        `toml:"recent_window"`
	RecentMaxMessages int           `toml:"recent_max_messages"`
	RecentMaxBytes    int           `toml:"recent_max_bytes"`
}

func Defaults() Config {
	return Config{StateDir: "~/.local/share/q-agent", Provider: Provider{Name: "ollama", Model: "qwen3"}, Telegram: Telegram{TokenEnv: "TELEGRAM_BOT_TOKEN"}, Sandbox: Sandbox{Bubblewrap: "bwrap", NewUIDMap: "newuidmap", NewGIDMap: "newgidmap", MMdebstrap: "mmdebstrap"}, Limits: Limits{ToolDiscovery: "auto", MaxSteps: 8, MaxConcurrent: 2, TaskTimeout: "5m", InteractiveTaskTimeout: "15m", ShellTimeout: "2m", ShellPromptTimeout: "90s", ShellMaxExtends: 2}, Memory: Memory{Enabled: true, DigestAt: "00:00", MaxBytes: 32768, MaxContextBytes: 6000, MaxPendingBytes: 4 << 20}, Proactive: Proactive{Enabled: true, ActiveTime: "09:00-22:00", MaxPerDay: 1, Cooldown: "6h", SkipRecentActivity: "60m", Kinds: []string{"reminder", "warmth", "comfort", "suggestion"}, GroupPolicy: "conservative", RecentWindow: "12h", RecentMaxMessages: 200, RecentMaxBytes: 32768}, Learning: Learning{IdleWait: "30m"}}
}
func Load(path string) (Config, error) {
	c := Defaults()
	path, err := absolute(path, ".")
	if err != nil {
		return c, err
	}
	// Clear the default credential name before decoding so an omitted
	// token_env stays empty and can be distinguished from an explicitly
	// configured one. The default is restored below when no token_path
	// is configured.
	c.Telegram.TokenEnv = ""
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return c, err
	}
	if len(data) > 1<<20 {
		return c, fmt.Errorf("configuration exceeds 1 MiB")
	}
	d := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields()
	if err = d.Decode(&c); err != nil {
		if hint := misplacedHintFromData(data); hint != "" {
			return c, fmt.Errorf("%w; %s", err, hint)
		}
		if hint := mcpHintFromData(data); hint != "" {
			return c, fmt.Errorf("%w; %s", err, hint)
		}
		return c, err
	}
	switch c.ChatGPT.Transport {
	case "", "http", "websocket":
	default:
		return c, fmt.Errorf("chatgpt.transport must be http or websocket")
	}
	dir := filepath.Dir(path)
	if err := normalizeProviders(&c, dir); err != nil {
		return c, err
	}
	if err := normalizeTelegram(&c, dir); err != nil {
		return c, err
	}
	if err := validateLimits(&c); err != nil {
		return c, err
	}
	if err := normalizeMemory(&c); err != nil {
		return c, err
	}
	if err := normalizeProactive(&c); err != nil {
		return c, err
	}
	if err := normalizeLearning(&c, data); err != nil {
		return c, err
	}
	if c.ImageGeneration != (ImageGeneration{}) && !c.ImageGeneration.Valid() {
		return c, fmt.Errorf("invalid image_generation provider, model or Telegram scope")
	}
	if c.Speech != (Speech{}) && !c.Speech.Valid() {
		return c, fmt.Errorf("invalid speech provider or Telegram scope")
	}
	if err := validateHTTPAPI(c); err != nil {
		return c, err
	}
	if err := normalizeMCP(&c); err != nil {
		return c, err
	}
	if err := resolvePaths(&c, dir); err != nil {
		return c, err
	}
	return c, nil
}

func absolute(path, base string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			path = home
		} else {
			path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	return filepath.Abs(path)
}

func (c Config) TaskDuration() time.Duration {
	d, _ := time.ParseDuration(c.Limits.TaskTimeout)
	return d
}
func (c Config) ShellDuration() time.Duration {
	d, _ := time.ParseDuration(c.Limits.ShellTimeout)
	return d
}

// ShellPromptWait bounds how long a shell-timeout prompt waits for extend/kill.
func (c Config) ShellPromptWait() time.Duration {
	if c.Limits.ShellPromptTimeout == "" {
		return 90 * time.Second
	}
	if d, err := time.ParseDuration(c.Limits.ShellPromptTimeout); err == nil && d > 0 {
		return d
	}
	return 90 * time.Second
}

// ShellExtends caps user-approved shell extensions per call.
func (c Config) ShellExtends() int {
	if c.Limits.ShellMaxExtends <= 0 {
		return 2
	}
	return c.Limits.ShellMaxExtends
}

// IsValidKey reports whether key can be read or written via the console.
// Static keys come from Defaults(); dynamic providers.<name>.<field> keys are
// accepted for any supported adapter so new extras can be added.
func IsValidKey(key string) bool {
	if _, ok := Values(Defaults())[key]; ok {
		return true
	}
	if provider, field, ok := ParseProvidersKey(key); ok {
		return ValidProviderAdapter(provider) && validProviderField(field)
	}
	if server, field, ok := ParseMCPServersKey(key); ok {
		return validMCPServerName(server) && validMCPField(field)
	}
	return false
}

// misplacedHintFromData scans raw TOML keys and returns a placement hint when
// provider fields sit outside provider settings. It returns "" when the file
// does not parse or nothing looks misplaced.
func misplacedHintFromData(data []byte) string {
	occs, _, err := scanKeys(data)
	if err != nil {
		return ""
	}
	for _, o := range occs {
		if hint, ok := misplacedProviderHint(o.key); ok {
			return hint + " (offending key: " + o.key + ")"
		}
	}
	return ""
}

// InteractiveTaskDuration is the total budget from task start once a managed
// process is opened. The runtime preserves a longer ordinary task budget.
func (c Config) InteractiveTaskDuration() time.Duration {
	if d, err := time.ParseDuration(c.Limits.InteractiveTaskTimeout); err == nil && d > 0 {
		return d
	}
	return 15 * time.Minute
}

func resolvePaths(c *Config, dir string) error {
	var err error
	c.StateDir, err = absolute(c.StateDir, dir)
	if err != nil {
		return err
	}
	if c.ChatGPT.OAuthPath != "" {
		c.ChatGPT.OAuthPath, err = absolute(c.ChatGPT.OAuthPath, dir)
		if err != nil {
			return err
		}
	}
	if c.ChatGPT.HostPath != "" {
		c.ChatGPT.HostPath, err = absolute(c.ChatGPT.HostPath, dir)
		if err != nil {
			return err
		}
	}
	if c.Sandbox.BaseImage == "" {
		c.Sandbox.BaseImage = filepath.Join(c.StateDir, "images", "debian-trixie.tar")
	} else {
		c.Sandbox.BaseImage, err = absolute(c.Sandbox.BaseImage, dir)
		if err != nil {
			return err
		}
	}
	if c.Sandbox.Worker == "" && c.Sandbox.Enabled {
		c.Sandbox.Worker, err = os.Executable()
	} else if c.Sandbox.Worker != "" {
		c.Sandbox.Worker, err = absolute(c.Sandbox.Worker, dir)
	}
	return err
}
