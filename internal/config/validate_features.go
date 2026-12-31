package config

import (
	"fmt"
	"strings"
	"time"
)

// parseDigestAt parses a daily HH:MM wall time for the memory digest sweep.
func parseDigestAt(s string) (hour, min int, err error) {
	var h, m int
	if _, err := fmt.Sscanf(s, "%d:%d", &h, &m); err != nil {
		return 0, 0, fmt.Errorf("invalid memory digest_at %q: want HH:MM", s)
	}
	if h < 0 || h > 23 || m < 0 || m > 59 || len(s) != 5 || s[2] != ':' {
		return 0, 0, fmt.Errorf("invalid memory digest_at %q: want HH:MM", s)
	}
	return h, m, nil
}

// parseActiveTime parses a daily active window HH:MM-HH:MM for the proactive
// companion. Start and end are minutes since midnight; equal values are
// rejected as an empty window. Overnight windows (end <= start, e.g.
// 22:00-02:00) are allowed and match evening plus after-midnight.
func parseActiveTime(s string) (startMin, endMin int, err error) {
	parts := strings.Split(s, "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid proactive active_time %q: want HH:MM-HH:MM", s)
	}
	sh, sm, err := parseDigestAt(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid proactive active_time %q: want HH:MM-HH:MM", s)
	}
	eh, em, err := parseDigestAt(strings.TrimSpace(parts[1]))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid proactive active_time %q: want HH:MM-HH:MM", s)
	}
	startMin, endMin = sh*60+sm, eh*60+em
	if startMin == endMin {
		return 0, 0, fmt.Errorf("invalid proactive active_time %q: empty window", s)
	}
	return startMin, endMin, nil
}

func validateLimits(c *Config) error {
	switch c.Limits.ToolDiscovery {
	case "auto", "always", "never":
	default:
		return fmt.Errorf("limits.tool_discovery must be auto, always or never")
	}
	if c.Limits.MaxSteps < 1 || c.Limits.MaxConcurrent < 1 || c.Limits.MaxConcurrent > 2 {
		return fmt.Errorf("positive limits required; max_concurrent must be 1 or 2")
	}
	for _, s := range []string{c.Limits.TaskTimeout, c.Limits.ShellTimeout} {
		if d, e := time.ParseDuration(s); e != nil || d <= 0 {
			return fmt.Errorf("invalid positive duration %q", s)
		}
	}
	if c.Limits.InteractiveTaskTimeout != "" {
		if d, e := time.ParseDuration(c.Limits.InteractiveTaskTimeout); e != nil || d <= 0 {
			return fmt.Errorf("invalid limits.interactive_task_timeout")
		}
	}
	if c.Limits.ShellPromptTimeout != "" {
		if d, e := time.ParseDuration(c.Limits.ShellPromptTimeout); e != nil || d <= 0 {
			return fmt.Errorf("invalid positive duration %q", c.Limits.ShellPromptTimeout)
		}
	}
	if c.Limits.ShellMaxExtends < 0 {
		return fmt.Errorf("shell_max_extends must not be negative")
	}
	return nil
}

func normalizeMemory(c *Config) error {
	if c.Memory.DigestAt == "" {
		c.Memory.DigestAt = "00:00"
	}
	if _, _, err := parseDigestAt(c.Memory.DigestAt); err != nil {
		return err
	}
	if c.Memory.Timezone != "" {
		if _, err := time.LoadLocation(c.Memory.Timezone); err != nil {
			return fmt.Errorf("invalid memory timezone: %w", err)
		}
	}
	if c.Memory.MaxBytes <= 0 {
		return fmt.Errorf("memory.max_bytes must be positive")
	}
	if c.Memory.MaxBytes > 1<<20 {
		return fmt.Errorf("memory.max_bytes must not exceed 1048576")
	}
	if c.Memory.MaxPendingBytes <= 0 {
		return fmt.Errorf("memory.max_pending_bytes must be positive")
	}
	if c.Memory.MaxPendingBytes > 64<<20 {
		return fmt.Errorf("memory.max_pending_bytes must not exceed 67108864")
	}
	if c.Memory.MaxContextBytes <= 0 {
		return fmt.Errorf("memory.max_context_bytes must be positive")
	}
	if c.Memory.MaxContextBytes > 200000 {
		return fmt.Errorf("memory.max_context_bytes must not exceed 200000")
	}
	if err := migrateLegacyModelOverride("memory", &c.Memory.Model, &c.Memory.Override, *c); err != nil {
		return err
	}
	if err := validateModelOverride("memory.override", &c.Memory.Override, *c); err != nil {
		return err
	}
	return nil
}

func normalizeProactive(c *Config) error {
	if c.Proactive.ActiveTime == "" {
		c.Proactive.ActiveTime = Defaults().Proactive.ActiveTime
	}
	if _, _, err := parseActiveTime(c.Proactive.ActiveTime); err != nil {
		return err
	}
	if c.Proactive.Timezone != "" {
		if _, err := time.LoadLocation(c.Proactive.Timezone); err != nil {
			return fmt.Errorf("invalid proactive timezone: %w", err)
		}
	}
	if c.Proactive.Cooldown == "" {
		c.Proactive.Cooldown = "6h"
	}
	if d, e := time.ParseDuration(c.Proactive.Cooldown); e != nil || d <= 0 {
		return fmt.Errorf("invalid proactive.cooldown %q: want positive duration", c.Proactive.Cooldown)
	}
	if c.Proactive.SkipRecentActivity == "" {
		c.Proactive.SkipRecentActivity = "60m"
	}
	if d, e := time.ParseDuration(c.Proactive.SkipRecentActivity); e != nil || d <= 0 {
		return fmt.Errorf("invalid proactive.skip_recent_activity %q: want positive duration", c.Proactive.SkipRecentActivity)
	}
	if c.Proactive.MaxPerDay <= 0 {
		return fmt.Errorf("proactive.max_per_day must be positive")
	}
	if len(c.Proactive.Kinds) == 0 {
		c.Proactive.Kinds = Defaults().Proactive.Kinds
	}
	for _, k := range c.Proactive.Kinds {
		switch k {
		case "reminder", "warmth", "comfort", "suggestion":
		default:
			return fmt.Errorf("invalid proactive kind %q: want reminder|warmth|comfort|suggestion", k)
		}
	}
	if c.Proactive.GroupPolicy == "" {
		c.Proactive.GroupPolicy = "conservative"
	}
	switch c.Proactive.GroupPolicy {
	case "conservative", "off", "same":
	default:
		return fmt.Errorf("invalid proactive.group_policy %q: want conservative|off|same", c.Proactive.GroupPolicy)
	}
	if c.Proactive.RecentWindow == "" {
		c.Proactive.RecentWindow = Defaults().Proactive.RecentWindow
	}
	if d, e := time.ParseDuration(c.Proactive.RecentWindow); e != nil || d <= 0 || d > 7*24*time.Hour {
		return fmt.Errorf("invalid proactive.recent_window %q: want positive duration up to 168h", c.Proactive.RecentWindow)
	}
	if c.Proactive.RecentMaxMessages == 0 {
		c.Proactive.RecentMaxMessages = Defaults().Proactive.RecentMaxMessages
	}
	if c.Proactive.RecentMaxMessages < 10 || c.Proactive.RecentMaxMessages > 1000 {
		return fmt.Errorf("invalid proactive.recent_max_messages %d: want 10-1000", c.Proactive.RecentMaxMessages)
	}
	if c.Proactive.RecentMaxBytes == 0 {
		c.Proactive.RecentMaxBytes = Defaults().Proactive.RecentMaxBytes
	}
	if c.Proactive.RecentMaxBytes < 1024 || c.Proactive.RecentMaxBytes > 1<<20 {
		return fmt.Errorf("invalid proactive.recent_max_bytes %d: want 1024-1048576", c.Proactive.RecentMaxBytes)
	}
	if err := migrateLegacyModelOverride("proactive", &c.Proactive.Model, &c.Proactive.Override, *c); err != nil {
		return err
	}
	if err := validateModelOverride("proactive.override", &c.Proactive.Override, *c); err != nil {
		return err
	}
	return nil
}
