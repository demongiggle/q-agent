package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
)

func TestLoadValidationOrderAndPartialConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "q-agent.toml")
	// Each case repairs the first failure in the previous case. A single
	// extra provider keeps its failure independent of map iteration order.
	body := `state_dir = 'data'
[provider]
name = 'openai'
model = 'main'
api_key_path = 'keys/main'
thinking = ' HIGH '
[providers.opencode-go]
name = 'ollama'
model = 'extra'
[telegram]
token_env = 'TG_CUSTOM'
token_path = 'keys/telegram'
approved_user_ids = [2, 2, 0, -9]
approved_chat_ids = [3, 2, -10, 0]
admin_user_ids = [3]
[limits]
max_concurrent = 3
[memory]
digest_at = ''
max_bytes = 0
model = 'notes'
[proactive]
active_time = ''
max_per_day = 0
[learning]
enabled = true
include_private_chats = true
schedule = '23:00-03:00'
idle_wait = ''
auto_research_model = ' example:cloud '
[mcp.servers.docs]
transport = 'http'
url = 'http://example.org/mcp'
[sandbox]
enabled = true
`
	for _, tc := range []struct {
		name, wantError, broken, fixed string
		assertPartial                  func(*testing.T, Config)
	}{
		{"extra provider", "providers.opencode-go.name must match its table name", "name = 'ollama'", "name = 'opencode-go'", func(t *testing.T, c Config) {
			if c.Providers["opencode-go"].Name != "ollama" || c.Telegram.TokenPath != "keys/telegram" {
				t.Fatalf("provider or later field normalized prematurely: %+v %+v", c.Providers, c.Telegram)
			}
		}},
		{"Telegram token sources", "telegram.token_env and telegram.token_path are mutually exclusive", "token_env = 'TG_CUSTOM'", "token_env = ''", func(t *testing.T, c Config) {
			if c.Providers["opencode-go"].APIKeyEnv != "OPENCODE_GO_API_KEY" ||
				c.Telegram.TokenEnv != "TG_CUSTOM" || len(c.Telegram.ApprovedUsers) != 4 || len(c.Telegram.AllowedUsers) != 0 {
				t.Fatalf("partially loaded providers/Telegram: %+v %+v", c.Providers, c.Telegram)
			}
		}},
		{"limits", "positive limits required; max_concurrent must be 1 or 2", "max_concurrent = 3", "max_concurrent = 2", func(t *testing.T, c Config) {
			if c.Telegram.TokenEnv != "" || c.Telegram.TokenPath != filepath.Join(dir, "keys", "telegram") ||
				!slices.Equal(c.Telegram.AllowedUsers, []int64{2, 3}) || !slices.Equal(c.Telegram.AllowedGroups, []int64{-10}) ||
				c.Telegram.ApprovedUsers != nil || c.Telegram.ApprovedChats != nil || c.Memory.DigestAt != "" {
				t.Fatalf("partially loaded Telegram/memory: %+v %+v", c.Telegram, c.Memory)
			}
		}},
		{"memory", "memory.max_bytes must be positive", "max_bytes = 0", "max_bytes = 1", func(t *testing.T, c Config) {
			if c.Memory.DigestAt != "00:00" || c.Memory.Model != "notes" || c.Memory.Override != (ModelOverride{}) || c.Proactive.ActiveTime != "" {
				t.Fatalf("partially loaded memory/proactive: %+v %+v", c.Memory, c.Proactive)
			}
		}},
		{"proactive", "proactive.max_per_day must be positive", "max_per_day = 0", "max_per_day = 1", func(t *testing.T, c Config) {
			if c.Memory.Model != "" || c.Memory.Override.Model != "notes" || c.Proactive.ActiveTime != "09:00-22:00" || c.Learning.IdleWait != "" {
				t.Fatalf("partially loaded memory/proactive/learning: %+v %+v %+v", c.Memory, c.Proactive, c.Learning)
			}
		}},
		{"learning", "learning.auto_research_model requires an installed local Ollama model", " example:cloud ", " qwen3:4b ", func(t *testing.T, c Config) {
			if c.Learning.AutoResearchModel != "example:cloud" || c.Learning.IdleWait != "30m" {
				t.Fatalf("partially loaded learning: %+v", c.Learning)
			}
		}},
		{"MCP", `mcp.servers."docs".url: plain http is only allowed for loopback (127.0.0.0/8, ::1, localhost); use https`, "http://example.org/mcp", "https://example.org/mcp", func(t *testing.T, c Config) {
			if c.Learning.AutoResearchModel != "qwen3:4b" || c.MCP.Servers["docs"].ConnectTimeout != "" {
				t.Fatalf("partially loaded learning/MCP: %+v %+v", c.Learning, c.MCP)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeConfig(t, path, body)
			c, err := Load(path)
			if err == nil || err.Error() != tc.wantError {
				t.Fatalf("Load error = %v, want %q", err, tc.wantError)
			}
			if c.Provider.Thinking != "high" || c.Provider.APIKeyPath != filepath.Join(dir, "keys", "main") ||
				c.StateDir != "data" || c.Sandbox.BaseImage != "" || c.Sandbox.Worker != "" {
				t.Fatalf("main provider or final paths at failure: %+v %q %+v", c.Provider, c.StateDir, c.Sandbox)
			}
			tc.assertPartial(t, c)
		})
		body = strings.Replace(body, tc.broken, tc.fixed, 1)
	}
	writeConfig(t, path, body)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if c.StateDir != filepath.Join(dir, "data") || c.Sandbox.BaseImage != filepath.Join(dir, "data", "images", "debian-trixie.tar") ||
		c.Sandbox.Worker != executable || c.MCPActive() || c.MCP.Servers["docs"].CallTimeoutDuration() != time.Minute {
		t.Fatalf("final paths and disabled MCP: %q %+v %+v", c.StateDir, c.Sandbox, c.MCP)
	}
}

func TestLoadExplicitEnvironmentAndRelativePaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeConfig(t, path, `state_dir = 'state'
[telegram]
token_env = 'Q_AGENT_TEST_CONFIG_TOKEN'
[chatgpt]
oauth_path = 'keys/oauth.json'
host_path = 'keys/host-id'
[sandbox]
enabled = false
worker = 'bin/worker'
base_image = 'images/custom.tar'
`)
	t.Setenv("Q_AGENT_TEST_CONFIG_TOKEN", "synthetic-custom-token")
	t.Setenv("TELEGRAM_BOT_TOKEN", "synthetic-default-token")
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	token, err := c.Telegram.Token()
	if err != nil || token != "synthetic-custom-token" || c.Telegram.TokenEnv != "Q_AGENT_TEST_CONFIG_TOKEN" || c.Telegram.TokenPath != "" {
		t.Fatalf("explicit Telegram token source was not used: %v", err)
	}
	for _, item := range []struct{ name, got, want string }{
		{"state_dir", c.StateDir, "state"},
		{"chatgpt.oauth_path", c.ChatGPT.OAuthPath, "keys/oauth.json"},
		{"chatgpt.host_path", c.ChatGPT.HostPath, "keys/host-id"},
		{"sandbox.worker", c.Sandbox.Worker, "bin/worker"},
		{"sandbox.base_image", c.Sandbox.BaseImage, "images/custom.tar"},
	} {
		if want := filepath.Join(dir, filepath.FromSlash(item.want)); item.got != want {
			t.Errorf("%s = %q, want %q", item.name, item.got, want)
		}
	}
}

func TestLoadConfigurationByteLimit(t *testing.T) {
	const limit = 1 << 20
	const config = "state_dir = 'state'\n# "
	path := filepath.Join(t.TempDir(), "config.toml")
	// Each padding rune uses two bytes, so the test also distinguishes byte
	// counting from rune counting. A trailing ASCII byte crosses the limit.
	body := config + strings.Repeat("é", (limit-len(config))/2)
	body += strings.Repeat(" ", limit-len(body))
	writeConfig(t, path, body)
	c, err := Load(path)
	if err != nil || c.StateDir != filepath.Join(filepath.Dir(path), "state") {
		t.Fatalf("exactly 1 MiB: state_dir=%q, error=%v", c.StateDir, err)
	}
	writeConfig(t, path, body+" ")
	if _, err := Load(path); err == nil || err.Error() != "configuration exceeds 1 MiB" {
		t.Fatalf("1 MiB plus one byte: %v", err)
	}
}

func TestLoadDiagnosticHintsAndCredentialRedaction(t *testing.T) {
	const marker = "synthetic-credential-marker"
	for _, tc := range []struct {
		name, body, want string
		unknown          bool
	}{
		{"root placement", "api_key_env = '" + marker + "'", "offending key: api_key_env", true},
		{"unknown MCP field", "[mcp.servers.docs]\nheaders = ['" + marker + "']", `unknown configuration key "mcp.servers.docs.headers"; want mcp.servers.<name>.`, true},
		{"generic strict field", "unexpected = '" + marker + "'", "strict mode: fields in the document are missing in the target struct", true},
		{"MCP credentials in URL", "[mcp.servers.docs]\ntransport = 'http'\nurl = 'https://user:" + marker + "@example.org/mcp'", `mcp.servers."docs".url must not contain credentials`, false},
		{"malformed MCP URL", "[mcp.servers.docs]\ntransport = 'http'\nurl = 'https://user:" + marker + "@example.org/%g'", `mcp.servers."docs".url is invalid: want http(s) URL with a host`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, tc.body+"\n")
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), marker) {
				t.Fatalf("Load diagnostic = %v, want %q without the marker", err, tc.want)
			}
			var strict *toml.StrictMissingError
			if errors.As(err, &strict) != tc.unknown {
				t.Fatalf("strict decoder error classification: %T", err)
			}
			report := Check(path)
			if report.Valid || !slices.Equal(report.Errors, []string{err.Error()}) ||
				strings.Contains(strings.Join(report.Warnings, "\n"), marker) {
				t.Fatalf("Check report: %+v", report)
			}
		})
	}
}

func TestLoadMCPServerValidationOrder(t *testing.T) {
	path := writeMCPConfig(t, `[mcp.servers.z]
transport = 'sse'
[mcp.servers.b]
transport = 'http'
url = 'https://example.org/mcp'
call_timeout = '11m'
[mcp.servers.a]
enabled = true
transport = 'http'
url = 'http://[::1]/mcp'
call_timeout = '10m'
`)
	c, err := Load(path)
	const want = `mcp.servers."b".call_timeout is invalid: want positive duration up to 10m (got "11m")`
	if err == nil || err.Error() != want {
		t.Fatalf("Load error = %v, want %q", err, want)
	}
	a := c.MCP.Servers["a"]
	if a.ConnectTimeout != "10s" || a.CallTimeoutDuration() != 10*time.Minute ||
		c.MCP.Servers["b"].ConnectTimeout != "" || c.MCP.Servers["z"].ConnectTimeout != "" {
		t.Fatalf("partial MCP server normalization: %+v", c.MCP.Servers)
	}
	if enabled := c.EnabledMCPServers(); len(enabled) != 1 || enabled["a"].URL != "http://[::1]/mcp" {
		t.Fatalf("enabled MCP servers: %+v", enabled)
	}
}

func TestLoadSectionDiagnostics(t *testing.T) {
	for _, tc := range []struct{ name, body, diagnostic string }{
		{"invalid default provider first", "[provider]\nname = 'unknown'\n[telegram]\nallowed_users = [0]", `unknown provider "unknown"`},
		{"shell time", "[limits]\nshell_timeout = '-7s'", `invalid positive duration "-7s"`},
		{"shell prompt time", "[limits]\nshell_prompt_timeout = 'soon'", `invalid positive duration "soon"`},
		{"shell extensions", "[limits]\nshell_max_extends = -1", "shell_max_extends must not be negative"},
		{"bad proactive end", "[proactive]\nactive_time = '23:00-24:00'", `invalid proactive active_time "23:00-24:00": want HH:MM-HH:MM`},
		{"empty proactive window", "[proactive]\nactive_time = '23:00-23:00'", `invalid proactive active_time "23:00-23:00": empty window`},
		{"proactive timezone", "[proactive]\ntimezone = 'Invalid/Zone'", "invalid proactive timezone:"},
		{"proactive cooldown", "[proactive]\ncooldown = '0s'", `invalid proactive.cooldown "0s": want positive duration`},
		{"proactive silence", "[proactive]\nskip_recent_activity = '-1m'", `invalid proactive.skip_recent_activity "-1m": want positive duration`},
		{"proactive kind", "[proactive]\nkinds = ['other']", `invalid proactive kind "other": want reminder|warmth|comfort|suggestion`},
		{"proactive group policy", "[proactive]\ngroup_policy = 'other'", `invalid proactive.group_policy "other": want conservative|off|same`},
		{"automatic research without memory", "[memory]\nenabled = false\n[learning]\nenabled = true\nschedule = '23:00-03:00'\ninclude_group_chats = true\nauto_research_model = 'local'", "learning.auto_research_model requires memory, a learning schedule, and an enabled chat type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, tc.body)
			if _, err := Load(path); err == nil || !strings.HasPrefix(err.Error(), tc.diagnostic) {
				t.Fatalf("diagnostic = %v, want prefix %q", err, tc.diagnostic)
			}
		})
	}
}
