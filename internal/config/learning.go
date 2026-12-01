package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"q-agent/internal/learning"
)

// Learning configures the opt-in Autonomous Curious Agent (ACA) features.
// Disabled by default (enabled = false). Internal budgets, selection quotas,
// and source rules use conservative built-in defaults.
type Learning struct {
	Enabled             bool     `toml:"enabled"`
	ChatRecall          bool     `toml:"chat_recall"`
	AutoResearchModel   string   `toml:"auto_research_model"`
	IncludePrivateChats bool     `toml:"include_private_chats"`
	IncludeGroupChats   bool     `toml:"include_group_chats"`
	AllowDomains        []string `toml:"allow_domains"`
	BlockDomains        []string `toml:"block_domains"`
	ExcludedTerms       []string `toml:"excluded_terms"`
	Schedule            string   `toml:"schedule"`
	Timezone            string   `toml:"timezone"`
	IdleWait            string   `toml:"idle_wait"`
}

// Policy builds the effective internal learning.Config from the simplified
// [learning] TOML section, filling internal budgets and selection settings
// from learning.DefaultConfig().
func (l Learning) Policy() learning.Config {
	cfg := learning.DefaultConfig()
	cfg.Enabled = l.Enabled
	cfg.Recall.ChatEnabled = l.ChatRecall
	cfg.Permissions.IncludePrivateChats = l.IncludePrivateChats
	cfg.Permissions.IncludeGroupChats = l.IncludeGroupChats
	cfg.Permissions.AllowDomains = append([]string(nil), l.AllowDomains...)
	cfg.Permissions.BlockDomains = append([]string(nil), l.BlockDomains...)
	cfg.Permissions.ExcludedTerms = append([]string(nil), l.ExcludedTerms...)
	if l.Timezone != "" {
		cfg.Schedule.TimeZone = l.Timezone
	} else {
		cfg.Schedule.TimeZone = "Local"
	}
	if start, end, err := parseScheduleWindow(l.Schedule); err == nil {
		cfg.Schedule.Enabled = l.Enabled
		cfg.Schedule.WindowStart = start
		cfg.Schedule.WindowEnd = end
	}
	if d, err := time.ParseDuration(l.IdleWait); err == nil && d >= 0 {
		cfg.Schedule.IdleMinutes = int(d / time.Minute)
	}
	return cfg
}

func parseScheduleWindow(s string) (start, end string, err error) {
	parts := strings.Split(s, "-")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid learning.schedule %q: want HH:MM-HH:MM", s)
	}
	start, end = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	sh, sm, err := parseDigestAt(start)
	if err != nil {
		return "", "", fmt.Errorf("invalid learning.schedule %q: want HH:MM-HH:MM", s)
	}
	eh, em, err := parseDigestAt(end)
	if err != nil {
		return "", "", fmt.Errorf("invalid learning.schedule %q: want HH:MM-HH:MM", s)
	}
	if sh*60+sm == eh*60+em {
		return "", "", fmt.Errorf("invalid learning.schedule %q: empty window", s)
	}
	return start, end, nil
}

func normalizeLearning(c *Config, data []byte) error {
	// Load applies strict decoding first. Track presence separately so false
	// and empty strings remain meaningful overrides of the enabled defaults.
	if c.Learning.Enabled {
		var settings struct {
			Learning map[string]any `toml:"learning"`
		}
		if err := toml.Unmarshal(data, &settings); err != nil {
			return err
		}
		keys := settings.Learning
		if _, ok := keys["chat_recall"]; !ok {
			c.Learning.ChatRecall = true
		}
		_, dm := keys["include_private_chats"]
		_, group := keys["include_group_chats"]
		if !dm && !group {
			c.Learning.IncludePrivateChats = true
			c.Learning.IncludeGroupChats = true
		}
		if _, ok := keys["schedule"]; !ok {
			c.Learning.Schedule = "02:00-05:00"
		}
		if _, ok := keys["auto_research_model"]; !ok && c.Memory.Enabled && c.Learning.Schedule != "" &&
			(c.Learning.IncludePrivateChats || c.Learning.IncludeGroupChats) {
			c.Learning.AutoResearchModel = "auto"
		}
	}
	if c.Learning.IdleWait == "" {
		c.Learning.IdleWait = Defaults().Learning.IdleWait
	}
	if d, e := time.ParseDuration(c.Learning.IdleWait); e != nil || d < 0 {
		return fmt.Errorf("invalid learning.idle_wait %q: want non-negative duration", c.Learning.IdleWait)
	}
	if c.Learning.Timezone != "" {
		if _, err := time.LoadLocation(c.Learning.Timezone); err != nil {
			return fmt.Errorf("invalid learning timezone: %w", err)
		}
	}
	if c.Learning.Schedule != "" {
		if !c.Learning.Enabled {
			return fmt.Errorf("learning.schedule requires learning.enabled = true")
		}
		if _, _, err := parseScheduleWindow(c.Learning.Schedule); err != nil {
			return err
		}
	}
	c.Learning.AutoResearchModel = strings.TrimSpace(c.Learning.AutoResearchModel)
	if c.Learning.AutoResearchModel != "" {
		if !c.Memory.Enabled || c.Learning.Schedule == "" ||
			(!c.Learning.IncludePrivateChats && !c.Learning.IncludeGroupChats) {
			return fmt.Errorf("learning.auto_research_model requires memory, a learning schedule, and an enabled chat type")
		}
		if strings.Contains(strings.ToLower(c.Learning.AutoResearchModel), "cloud") {
			return fmt.Errorf("learning.auto_research_model requires an installed local Ollama model")
		}
	}
	return nil
}
