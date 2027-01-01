package runtime

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"q-agent/internal/llm"
)

const currentTimeName = "get_current_time"

const maxCurrentTimeArgsBytes = 1024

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

var zoneName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)

func loadIANATimezone(name string) (*time.Location, bool) {
	// Exclude system-specific zoneinfo files and aliases before consulting tzdata.
	if len(name) > 64 || !zoneName.MatchString(name) || strings.EqualFold(name, "local") ||
		name == "localtime" || name == "posixrules" || strings.HasPrefix(name, "right/") || strings.HasPrefix(name, "posix/") {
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

func (r *Runtime) getCurrentTime(call llm.ToolCall) (string, error) {
	if len(call.Arguments) > maxCurrentTimeArgsBytes {
		return "", fmt.Errorf("arguments exceed size limit")
	}
	var args struct {
		Timezone string `json:"timezone"`
	}
	if err := decodeArguments(call.Arguments, &args); err != nil {
		return "", fmt.Errorf("invalid time arguments")
	}
	var (
		tzName        string
		loc           *time.Location
		defaultUsed   bool
		defaultSource string
	)
	if args.Timezone == "" {
		tzName, loc, defaultSource = r.defaultTimezone()
		defaultUsed = true
	} else {
		var ok bool
		loc, ok = loadIANATimezone(args.Timezone)
		if !ok {
			return "", fmt.Errorf("invalid IANA timezone")
		}
		tzName = args.Timezone
	}
	now := r.currentTime().In(loc)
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
