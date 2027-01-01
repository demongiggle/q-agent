package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"q-agent/internal/learning"
	"q-agent/internal/llm"
	"q-agent/internal/mcpclient"
	"q-agent/internal/state"
)

type currentTimeResult struct {
	Timezone         string `json:"timezone"`
	DefaultTimezone  bool   `json:"default_timezone"`
	DefaultSource    string `json:"default_source"`
	Date             string `json:"date"`
	Weekday          string `json:"weekday"`
	RFC3339          string `json:"rfc3339"`
	UTCOffset        string `json:"utc_offset"`
	UTCOffsetSeconds int    `json:"utc_offset_seconds"`
	Abbreviation     string `json:"abbreviation"`
	IsDST            bool   `json:"is_dst"`
}

func execCurrentTime(t *testing.T, tools *scheduleTools, raw string) currentTimeResult {
	t.Helper()
	out, err := tools.Execute(t.Context(), discoveryCall(currentTimeName, raw))
	must(t, err)
	var got currentTimeResult
	must(t, json.Unmarshal([]byte(out), &got))
	return got
}

func TestCurrentTimeDefaults(t *testing.T) {
	fixed := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)
	r, _, _ := fixture(t)
	r.now = func() time.Time { return fixed }
	owner := input(1, 1, 0, 1, "what time is it")
	tools := &scheduleTools{base: noTools{}, runtime: r, owner: owner}

	got := execCurrentTime(t, tools, `{}`)
	if got.Timezone != "UTC" || !got.DefaultTimezone || got.DefaultSource != "utc" ||
		got.Date != "2026-06-15" || got.Weekday != "Monday" ||
		got.RFC3339 != "2026-06-15T10:30:00Z" || got.UTCOffset != "+00:00" ||
		got.UTCOffsetSeconds != 0 || got.Abbreviation != "UTC" || got.IsDST {
		t.Fatalf("unexpected UTC default: %+v", got)
	}

	// Null/empty timezone behaves identically to omission and reports default.
	for _, raw := range []string{`{"timezone":""}`, `{"timezone":null}`} {
		g := execCurrentTime(t, tools, raw)
		if g.Timezone != "UTC" || !g.DefaultTimezone || g.DefaultSource != "utc" {
			t.Fatalf("%s => %+v", raw, g)
		}
	}

	// Reuse existing configured timezones in priority order without adding new settings.
	r.Config.Learning.Timezone = "Asia/Tokyo"
	got = execCurrentTime(t, tools, `{}`)
	if got.Timezone != "Asia/Tokyo" || !got.DefaultTimezone || got.DefaultSource != "learning.timezone" ||
		got.RFC3339 != "2026-06-15T19:30:00+09:00" || got.UTCOffset != "+09:00" {
		t.Fatalf("unexpected learning default: %+v", got)
	}

	r.Config.Proactive.Timezone = "Europe/London"
	got = execCurrentTime(t, tools, `{}`)
	if got.Timezone != "Europe/London" || !got.DefaultTimezone || got.DefaultSource != "proactive.timezone" ||
		got.RFC3339 != "2026-06-15T11:30:00+01:00" || got.UTCOffset != "+01:00" || !got.IsDST {
		t.Fatalf("unexpected proactive default: %+v", got)
	}

	r.Config.Memory.Timezone = "Asia/Taipei"
	got = execCurrentTime(t, tools, `{}`)
	if got.Timezone != "Asia/Taipei" || !got.DefaultTimezone || got.DefaultSource != "memory.timezone" ||
		got.RFC3339 != "2026-06-15T18:30:00+08:00" || got.UTCOffset != "+08:00" || got.UTCOffsetSeconds != 8*3600 {
		t.Fatalf("unexpected memory default: %+v", got)
	}

	// Explicit timezone overrides default and omits default_source.
	rawOut, err := tools.Execute(t.Context(), discoveryCall(currentTimeName, `{"timezone":"America/New_York"}`))
	must(t, err)
	if strings.Contains(rawOut, "default_source") {
		t.Fatalf("explicit timezone should omit default_source: %s", rawOut)
	}
	var explicit currentTimeResult
	must(t, json.Unmarshal([]byte(rawOut), &explicit))
	if explicit.Timezone != "America/New_York" || explicit.DefaultTimezone || explicit.RFC3339 != "2026-06-15T06:30:00-04:00" {
		t.Fatalf("unexpected explicit result: %+v", explicit)
	}

	// Non-IANA "Local" in config is skipped in favor of reproducible UTC.
	r.Config.Memory.Timezone = "Local"
	r.Config.Proactive.Timezone = ""
	r.Config.Learning.Timezone = ""
	got = execCurrentTime(t, tools, `{}`)
	if got.Timezone != "UTC" || !got.DefaultTimezone || got.DefaultSource != "utc" {
		t.Fatalf("non-IANA Local should fall back to UTC: %+v", got)
	}
}

func TestCurrentTimeCrossDay(t *testing.T) {
	r, _, _ := fixture(t)
	owner := input(1, 1, 0, 1, "cross-day")
	tools := &scheduleTools{base: noTools{}, runtime: r, owner: owner}

	// One instant spanning three calendar dates simultaneously.
	r.now = func() time.Time { return time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC) }
	for _, tc := range []struct {
		tz      string
		date    string
		weekday string
		rfc3339 string
		offset  string
		offSec  int
	}{
		{"Pacific/Niue", "2026-06-14", "Sunday", "2026-06-14T23:30:00-11:00", "-11:00", -11 * 3600},
		{"UTC", "2026-06-15", "Monday", "2026-06-15T10:30:00Z", "+00:00", 0},
		{"Asia/Kolkata", "2026-06-15", "Monday", "2026-06-15T16:00:00+05:30", "+05:30", 5*3600 + 30*60},
		{"Asia/Kathmandu", "2026-06-15", "Monday", "2026-06-15T16:15:00+05:45", "+05:45", 5*3600 + 45*60},
		{"Pacific/Kiritimati", "2026-06-16", "Tuesday", "2026-06-16T00:30:00+14:00", "+14:00", 14 * 3600},
	} {
		got := execCurrentTime(t, tools, `{"timezone":"`+tc.tz+`"}`)
		if got.Timezone != tc.tz || got.DefaultTimezone || got.Date != tc.date || got.Weekday != tc.weekday ||
			got.RFC3339 != tc.rfc3339 || got.UTCOffset != tc.offset || got.UTCOffsetSeconds != tc.offSec {
			t.Errorf("%s: got %+v", tc.tz, got)
		}
	}

	// Year boundary cross-day: Dec 31 in New York, Jan 1 in Tokyo.
	r.now = func() time.Time { return time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC) }
	ny := execCurrentTime(t, tools, `{"timezone":"America/New_York"}`)
	if ny.Date != "2026-12-31" || ny.Weekday != "Thursday" || ny.RFC3339 != "2026-12-31T18:30:00-05:00" {
		t.Fatalf("year boundary NY: %+v", ny)
	}
	tokyo := execCurrentTime(t, tools, `{"timezone":"Asia/Tokyo"}`)
	if tokyo.Date != "2027-01-01" || tokyo.Weekday != "Friday" || tokyo.RFC3339 != "2027-01-01T08:30:00+09:00" {
		t.Fatalf("year boundary Tokyo: %+v", tokyo)
	}
}

func TestCurrentTimeDST(t *testing.T) {
	r, _, _ := fixture(t)
	owner := input(1, 1, 0, 1, "dst")
	tools := &scheduleTools{base: noTools{}, runtime: r, owner: owner}

	for _, tc := range []struct {
		name    string
		instant time.Time
		tz      string
		rfc3339 string
		offset  string
		offSec  int
		abbr    string
		isDST   bool
	}{
		{
			name:    "US spring forward before",
			instant: time.Date(2026, 3, 8, 6, 30, 0, 0, time.UTC),
			tz:      "America/New_York",
			rfc3339: "2026-03-08T01:30:00-05:00",
			offset:  "-05:00",
			offSec:  -5 * 3600,
			abbr:    "EST",
			isDST:   false,
		},
		{
			name:    "US spring forward after",
			instant: time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC),
			tz:      "America/New_York",
			rfc3339: "2026-03-08T03:30:00-04:00",
			offset:  "-04:00",
			offSec:  -4 * 3600,
			abbr:    "EDT",
			isDST:   true,
		},
		{
			name:    "US fall back first 01:30",
			instant: time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC),
			tz:      "America/New_York",
			rfc3339: "2026-11-01T01:30:00-04:00",
			offset:  "-04:00",
			offSec:  -4 * 3600,
			abbr:    "EDT",
			isDST:   true,
		},
		{
			name:    "US fall back second 01:30",
			instant: time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC),
			tz:      "America/New_York",
			rfc3339: "2026-11-01T01:30:00-05:00",
			offset:  "-05:00",
			offSec:  -5 * 3600,
			abbr:    "EST",
			isDST:   false,
		},
		{
			name:    "Southern hemisphere summer DST",
			instant: time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
			tz:      "Australia/Sydney",
			rfc3339: "2026-01-15T11:00:00+11:00",
			offset:  "+11:00",
			offSec:  11 * 3600,
			abbr:    "AEDT",
			isDST:   true,
		},
		{
			name:    "Southern hemisphere winter standard",
			instant: time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC),
			tz:      "Australia/Sydney",
			rfc3339: "2026-07-15T10:00:00+10:00",
			offset:  "+10:00",
			offSec:  10 * 3600,
			abbr:    "AEST",
			isDST:   false,
		},
		{
			name:    "Half-hour DST Lord Howe summer",
			instant: time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
			tz:      "Australia/Lord_Howe",
			rfc3339: "2026-01-15T11:00:00+11:00",
			offset:  "+11:00",
			offSec:  11 * 3600,
			abbr:    "+11",
			isDST:   true,
		},
		{
			name:    "Half-hour DST Lord Howe winter",
			instant: time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC),
			tz:      "Australia/Lord_Howe",
			rfc3339: "2026-07-15T10:30:00+10:30",
			offset:  "+10:30",
			offSec:  10*3600 + 30*60,
			abbr:    "+1030",
			isDST:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.now = func() time.Time { return tc.instant }
			got := execCurrentTime(t, tools, `{"timezone":"`+tc.tz+`"}`)
			if got.RFC3339 != tc.rfc3339 || got.UTCOffset != tc.offset || got.UTCOffsetSeconds != tc.offSec ||
				got.Abbreviation != tc.abbr || got.IsDST != tc.isDST {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestCurrentTimeValidation(t *testing.T) {
	r, _, _ := fixture(t)
	r.now = func() time.Time { return time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC) }
	tools := &scheduleTools{base: noTools{}, runtime: r, owner: input(1, 1, 0, 1, "")}

	invalid := []string{
		`{"timezone":"Mars/Olympus"}`,
		`{"timezone":"Asia/Not_A_City"}`,
		`{"timezone":"GMT+8"}`,
		`{"timezone":"+08:00"}`,
		`{"timezone":"UTC+8"}`,
		`{"timezone":"Local"}`,
		`{"timezone":"local"}`,
		`{"timezone":"localtime"}`,
		`{"timezone":"Asia//Taipei"}`,
		`{"timezone":"right/UTC"}`,
		`{"timezone":"../UTC"}`,
		`{"timezone":"/UTC"}`,
		`{"timezone":"Asia/../UTC"}`,
		`{"timezone":"   "}`,
		`{"timezone":" Asia/Taipei "}`,
		`{"timezone":"Asia/Taipei\n"}`,
		`{"timezone":"` + strings.Repeat("A", 65) + `"}`,
		`{"timezone":"UTC","extra":true}`,
		`{"timezone":123}`,
		`[]`,
		``,
		`{}{}`,
		`{"timezone":"` + strings.Repeat("x", maxCurrentTimeArgsBytes) + `"}`,
	}
	for _, raw := range invalid {
		if _, err := tools.Execute(t.Context(), discoveryCall(currentTimeName, raw)); err == nil {
			t.Errorf("expected error for %q", raw)
		}
	}

	// Error text must never echo raw untrusted timezone values.
	secret := "sk-live-secret-token-value"
	_, err := tools.Execute(t.Context(), discoveryCall(currentTimeName, `{"timezone":"`+secret+`"}`))
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("invalid timezone error leaked input: %v", err)
	}
}

func TestCurrentTimeSecurityAndLifecycle(t *testing.T) {
	r, _, _ := fixture(t)
	fixed := time.Date(2026, 3, 8, 6, 30, 0, 0, time.UTC)
	r.now = func() time.Time { return fixed }

	// Unauthorized user: hidden from schemas and denied at execute.
	unauthOwner := input(1, 999, 0, 999, "time")
	unauth := &scheduleTools{base: noTools{}, runtime: r, owner: unauthOwner}
	if hasTool(unauth.Schemas(), currentTimeName) {
		t.Fatal("unauthorized user received get_current_time schema")
	}
	if _, err := unauth.Execute(t.Context(), discoveryCall(currentTimeName, `{}`)); err == nil {
		t.Fatal("unauthorized user executed get_current_time")
	}

	// Cancelled and timed-out contexts are rejected.
	owner := input(2, 1, 0, 1, "time")
	tools := &scheduleTools{base: noTools{}, runtime: r, owner: owner}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := tools.Execute(cancelled, discoveryCall(currentTimeName, `{}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	if _, err := tools.Execute(expired, discoveryCall(currentTimeName, `{}`)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}

	// Post-learning-recall lock disables get_current_time too.
	lt := &learningTools{base: tools, runtime: r, owner: owner, recalled: true}
	if len(lt.Schemas()) != 0 {
		t.Fatal("recalled lock should hide get_current_time")
	}
	if _, err := lt.Execute(t.Context(), discoveryCall(currentTimeName, `{}`)); !errors.Is(err, learning.ErrDenied) {
		t.Fatalf("expected learning.ErrDenied, got %v", err)
	}

	// Tool discovery defers get_current_time and enforces search-before-invoke.
	r.Config.Limits.ToolDiscovery = "always"
	d := &discoveryTools{learningTools: &learningTools{base: tools, runtime: r, owner: owner}}
	d.StartTask(t.Context(), nil)
	defer d.CloseTask()
	initial := d.Schemas()
	if hasTool(initial, currentTimeName) || !hasTool(initial, toolSearchName) || !hasTool(initial, toolInvokeName) {
		t.Fatalf("get_current_time should be deferred: %+v", initial)
	}
	if _, err := d.Execute(t.Context(), discoveryCall(currentTimeName, `{}`)); err == nil {
		t.Fatal("direct call to deferred get_current_time must fail")
	}
	if _, err := d.Execute(t.Context(), discoveryCall(toolInvokeName, `{"name":"get_current_time","arguments":{}}`)); err == nil {
		t.Fatal("invoke before search must fail")
	}
	found, err := d.Execute(t.Context(), discoveryCall(toolSearchName, `{"query":"timezone"}`))
	must(t, err)
	if !strings.Contains(found, `"name":"get_current_time"`) {
		t.Fatalf("timezone search missed get_current_time: %s", found)
	}
	// Same-step invoke must still fail until next Schemas() boundary.
	if _, err := d.Execute(t.Context(), discoveryCall(toolInvokeName, `{"name":"get_current_time","arguments":{}}`)); err == nil {
		t.Fatal("same-step invoke should fail")
	}
	d.Schemas()
	out, err := d.Execute(t.Context(), discoveryCall(toolInvokeName, `{"name":"get_current_time","arguments":{"timezone":"Asia/Taipei"}}`))
	must(t, err)
	var got currentTimeResult
	must(t, json.Unmarshal([]byte(out), &got))
	if got.Timezone != "Asia/Taipei" || got.RFC3339 != "2026-03-08T14:30:00+08:00" {
		t.Fatalf("unexpected discovery invoke result: %+v", got)
	}
}

func TestCurrentTimeChainsWithScheduleViaDiscovery(t *testing.T) {
	r, _, _ := fixture(t)
	// Fixed clock 30 minutes before America/New_York DST spring-forward.
	fixed := time.Date(2026, 3, 8, 6, 30, 0, 0, time.UTC)
	r.now = func() time.Time { return fixed }
	r.Config.Limits.ToolDiscovery = "always"

	p := &learningToolProvider{replies: []llm.Message{
		{ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: toolSearchName, Arguments: json.RawMessage(`{"query":"get_current_time"}`)},
			{ID: "c2", Name: toolSearchName, Arguments: json.RawMessage(`{"query":"schedule_create"}`)},
		}},
		{ToolCalls: []llm.ToolCall{
			{ID: "c3", Name: toolInvokeName, Arguments: json.RawMessage(`{"name":"get_current_time","arguments":{"timezone":"America/New_York"}}`)},
		}},
		{ToolCalls: []llm.ToolCall{
			{ID: "c4", Name: toolInvokeName, Arguments: json.RawMessage(`{"name":"schedule_create","arguments":{"kind":"reminder","text":"NYC standup","at":"2026-03-08T09:00:00-04:00","repeat":"daily","timezone":"America/New_York"}}`)},
		}},
		{Content: "Scheduled daily NYC standup at 09:00 America/New_York."},
	}}
	r.Providers = func(state.Conversation) (llm.Provider, error) { return p, nil }

	owner := input(10, 1, 0, 1, "Check New York time and remind me daily at 09:00 New York time")
	must(t, r.Handle(t.Context(), owner))
	r.Wait()

	if len(p.requests) != 4 {
		t.Fatalf("expected 4 model steps, got %d", len(p.requests))
	}
	// Provider tool schemas must stay identical across every step for prompt cache reuse.
	firstSchemas, err := json.Marshal(p.requests[0].Tools)
	must(t, err)
	for i, req := range p.requests {
		if hasTool(req.Tools, currentTimeName) || hasTool(req.Tools, scheduleCreateName) {
			t.Fatalf("step %d leaked deferred tools into native schemas", i)
		}
		gotSchemas, err := json.Marshal(req.Tools)
		must(t, err)
		if string(gotSchemas) != string(firstSchemas) {
			t.Fatalf("step %d changed wire tool schemas", i)
		}
	}

	// Verify the model received the fixed-clock pre-DST New York timestamp.
	var sawTimeResult bool
	for _, msg := range p.requests[2].Messages {
		if msg.Role != "tool" || msg.ToolCallID != "c3" {
			continue
		}
		var envelope struct {
			Content string `json:"content"`
		}
		must(t, json.Unmarshal([]byte(msg.Content), &envelope))
		var got currentTimeResult
		must(t, json.Unmarshal([]byte(envelope.Content), &got))
		if got.Timezone == "America/New_York" && got.RFC3339 == "2026-03-08T01:30:00-05:00" && got.UTCOffset == "-05:00" && !got.IsDST {
			sawTimeResult = true
		}
	}
	if !sawTimeResult {
		t.Fatalf("missing fixed-clock NY time output in step 3 messages: %+v", p.requests[2].Messages)
	}

	// Verify schedule_create persisted the post-DST 09:00 EDT schedule anchored to America/New_York.
	live := r.Store.LiveSchedules(owner)
	if len(live) != 1 {
		t.Fatalf("expected 1 live schedule, got %+v", live)
	}
	wantAt := time.Date(2026, 3, 8, 13, 0, 0, 0, time.UTC) // 09:00-04:00 EDT
	if live[0].Timezone != "America/New_York" || live[0].Text != "NYC standup" || live[0].Repeat != "daily" || !live[0].At.Equal(wantAt) {
		t.Fatalf("unexpected schedule: %+v", live[0])
	}
}

func TestCurrentTimeMCPCollisionReserved(t *testing.T) {
	reserved := mcpclient.ReservedSet(reservedRuntimeTools()...)
	if !reserved[currentTimeName] {
		t.Fatal("get_current_time not in reserved set")
	}
	// Adapted MCP names include server prefix, and direct collisions with
	// reserved names are always disambiguated away from the reserved name.
	reserved[mcpclient.BaseAdaptedName("clock", "get_current_time")] = true
	assigned := mcpclient.ResolveAdaptedNames([]mcpclient.NameCandidate{{Server: "clock", Original: "get_current_time"}}, reserved)
	if assigned[0] == currentTimeName || assigned[0] == mcpclient.BaseAdaptedName("clock", "get_current_time") {
		t.Fatalf("MCP collision not resolved: %q", assigned[0])
	}
}

func TestCurrentTimeReadOnly(t *testing.T) {
	if !taskRead(discoveryCall(currentTimeName, "{}")) {
		t.Fatal("time query must not register a durable task effect")
	}
}
