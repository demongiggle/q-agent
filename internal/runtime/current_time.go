package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata"

	"q-agent/internal/agent"
	"q-agent/internal/llm"
	"q-agent/internal/platform"
	"q-agent/internal/process"
	"q-agent/internal/redaction"
)

// Time tool name owned by timeTools. The MCP wrapper reserves this name so
// adapted remote tools never collide with it.
const currentTimeName = "get_current_time"

const maxCurrentTimeArgsBytes = 1024

// timeTools exposes read-only timezone-aware clock queries. It sits inside
// learningTools so post-recall locking applies, and stays outside coreTool so
// tool discovery loads it on demand.
type timeTools struct {
	base    agent.Tools
	runtime *Runtime
	owner   platform.Message
}

func (r *Runtime) currentTime() time.Time {
	if r != nil && r.now != nil {
		return r.now()
	}
	return time.Now()
}

// defaultTimezone reuses an existing configured IANA timezone if present and
// otherwise falls back to UTC so results stay reproducible and directly usable
// with schedule_create without adding new user configuration.
func (r *Runtime) defaultTimezone() (name string, loc *time.Location, source string) {
	if r != nil {
		for _, candidate := range []struct {
			tz     string
			source string
		}{
			{r.Config.Memory.Timezone, "memory.timezone"},
			{r.Config.Proactive.Timezone, "proactive.timezone"},
			{r.Config.Learning.Timezone, "learning.timezone"},
		} {
			if loc, ok := loadIANATimezone(candidate.tz); ok {
				return candidate.tz, loc, candidate.source
			}
		}
	}
	return "UTC", time.UTC, "utc"
}

func loadIANATimezone(name string) (*time.Location, bool) {
	if name == "" || len(name) > 64 {
		return nil, false
	}
	if strings.TrimSpace(name) != name || strings.EqualFold(name, "local") {
		return nil, false
	}
	if strings.HasPrefix(name, "/") || strings.Contains(name, "..") || strings.ContainsAny(name, " \t\r\n\\") {
		return nil, false
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, false
	}
	return loc, true
}

func formatUTCOffset(seconds int) string {
	sign := "+"
	if seconds < 0 {
		sign = "-"
		seconds = -seconds
	}
	hours := seconds / 3600
	minutes := (seconds % 3600) / 60
	rem := seconds % 60
	if rem != 0 {
		return fmt.Sprintf("%s%02d:%02d:%02d", sign, hours, minutes, rem)
	}
	return fmt.Sprintf("%s%02d:%02d", sign, hours, minutes)
}

func currentTimeSchema() llm.Tool {
	return llm.Tool{
		Name:        currentTimeName,
		Description: "Return the current local date, weekday, RFC3339 timestamp, UTC offset, and DST status for an IANA timezone. Omit timezone to use the default timezone (explicitly reported in the result).",
		Parameters: object(map[string]any{
			"timezone": map[string]any{
				"type":        "string",
				"maxLength":   64,
				"description": "Optional IANA timezone, e.g. Asia/Taipei, America/New_York, Europe/London, UTC. Omit to use the default timezone.",
			},
		}),
	}
}

func (t *timeTools) SystemPrompt() string {
	if described, ok := t.base.(interface{ SystemPrompt() string }); ok {
		return described.SystemPrompt()
	}
	return agent.System
}

func (t *timeTools) Schemas() []llm.Tool {
	schemas := append([]llm.Tool(nil), t.base.Schemas()...)
	if t.runtime == nil || !t.runtime.allowed(t.owner) {
		return schemas
	}
	return append(schemas, currentTimeSchema())
}

func (t *timeTools) Execute(ctx context.Context, call llm.ToolCall) (string, error) {
	if call.Name != currentTimeName {
		return t.base.Execute(ctx, call)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if t.runtime == nil || !t.runtime.allowed(t.owner) {
		return "", fmt.Errorf("time access denied")
	}
	if len(call.Arguments) > maxCurrentTimeArgsBytes {
		return "", fmt.Errorf("arguments exceed size limit")
	}
	var args struct {
		Timezone string `json:"timezone"`
	}
	if err := decodeArguments(call.Arguments, &args); err != nil {
		return "", err
	}
	var (
		tzName        string
		loc           *time.Location
		defaultUsed   bool
		defaultSource string
	)
	if args.Timezone == "" {
		tzName, loc, defaultSource = t.runtime.defaultTimezone()
		defaultUsed = true
	} else {
		var ok bool
		loc, ok = loadIANATimezone(args.Timezone)
		if !ok {
			return "", fmt.Errorf("invalid IANA timezone")
		}
		tzName = args.Timezone
	}
	now := t.runtime.currentTime().In(loc)
	abbr, offsetSec := now.Zone()
	result := struct {
		Timezone         string `json:"timezone"`
		DefaultTimezone  bool   `json:"default_timezone"`
		DefaultSource    string `json:"default_source,omitempty"`
		Date             string `json:"date"`
		Weekday          string `json:"weekday"`
		RFC3339          string `json:"rfc3339"`
		UTCOffset        string `json:"utc_offset"`
		UTCOffsetSeconds int    `json:"utc_offset_seconds"`
		Abbreviation     string `json:"abbreviation"`
		IsDST            bool   `json:"is_dst"`
	}{
		Timezone:         tzName,
		DefaultTimezone:  defaultUsed,
		DefaultSource:    defaultSource,
		Date:             now.Format(time.DateOnly),
		Weekday:          now.Weekday().String(),
		RFC3339:          now.Format(time.RFC3339),
		UTCOffset:        formatUTCOffset(offsetSec),
		UTCOffsetSeconds: offsetSec,
		Abbreviation:     abbr,
		IsDST:            now.IsDST(),
	}
	out, err := json.Marshal(result)
	return string(out), err
}

func (t *timeTools) StartTask(ctx context.Context, p *redaction.Policy) {
	if scoped, ok := t.base.(interface {
		StartTask(context.Context, *redaction.Policy)
	}); ok {
		scoped.StartTask(ctx, p)
	}
}

func (t *timeTools) CloseTask() {
	if scoped, ok := t.base.(interface{ CloseTask() }); ok {
		scoped.CloseTask()
	}
}

func (t *timeTools) SetProcessHooks(hooks process.Hooks) {
	if setter, ok := t.base.(interface{ SetProcessHooks(process.Hooks) }); ok {
		setter.SetProcessHooks(hooks)
	}
}

func (t *timeTools) SetShellTimeoutHook(fn func(context.Context, string, []string) bool, maxExtends int) {
	if setter, ok := t.base.(shellHookSetter); ok {
		setter.SetShellTimeoutHook(fn, maxExtends)
	}
}

func (t *timeTools) TaskError() error {
	if scoped, ok := t.base.(interface{ TaskError() error }); ok {
		return scoped.TaskError()
	}
	return nil
}
