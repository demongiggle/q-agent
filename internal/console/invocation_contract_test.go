package console

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestConsoleDispatchAndOptionErrors(t *testing.T) {
	path := consoleConfig(t)
	for _, tc := range []struct {
		args            []string
		handled         bool
		stdout, message string
	}{
		{[]string{"serve", "--help"}, false, "", ""},
		{[]string{"-h"}, true, Help, ""},
		{[]string{"logout", "--config", path, "-h"}, true, Help, ""},
		{[]string{"login", "-h"}, true, Help, ""},
		{[]string{"config", "get", "--config"}, true, "", "--config requires a file"},
		{[]string{"models", "--config=", "--help"}, true, "", "--config requires a file"},
		{[]string{"models", "unknown"}, true, "", `unknown models action "unknown"; use --help`},
		{[]string{"config", "unknown"}, true, "", `unknown config action "unknown"; use --help`},
		{[]string{"config", "--json"}, true, "", "--json requires an explicit action (for example config show --json)"},
		{[]string{"config", "--config", "ignored", "get", "--json", "--config=" + path, "provider.model"}, true, "\"before\"\n", ""},
		{[]string{"config", "--config", path, "get", "--", "--json"}, true, "", `unknown configuration key "--json"`},
	} {
		var out, stderr bytes.Buffer
		handled, err := run(tc.args, noRead{t}, &out, &stderr, false)
		message := ""
		if err != nil {
			message = err.Error()
		}
		if handled != tc.handled || out.String() != tc.stdout || stderr.Len() != 0 || message != tc.message {
			t.Errorf("%v: handled=%v stdout=%q stderr=%q err=%v", tc.args, handled, &out, &stderr, err)
		}
	}
}

func TestConsoleModelWriteOutput(t *testing.T) {
	path := consoleConfig(t)
	const human = "restart_required = true\nsaved = true\n"
	const jsonResult = "{\"restart_required\":true,\"saved\":true}\n"
	const warning = "warning: `models set` is deprecated; use `models set-default` to change the default or `models add`/`models update` for extra providers\n"
	for _, tc := range []struct {
		args        []string
		out, stderr string
	}{
		{[]string{"set-default", "--model", "new"}, human, ""},
		{[]string{"set", "--model", "legacy", "--json"}, jsonResult, warning},
		{[]string{"add", "--provider", "openai", "--model", "extra", "--json"}, jsonResult, ""},
		{[]string{"update", "--provider", "openai", "--model", "edited"}, human, ""},
		{[]string{"remove", "--provider", "openai", "--json"}, jsonResult, ""},
	} {
		out, stderr, err := execute(t, path, "", false, append([]string{"models"}, tc.args...)...)
		if err != nil || out != tc.out || stderr != tc.stderr {
			t.Fatalf("%v: stdout=%q stderr=%q err=%v", tc.args, out, stderr, err)
		}
	}
}

func TestConsoleConfirmationFileBytes(t *testing.T) {
	const fixture = "# keep me\n[provider]\nname = 'ollama'\nmodel = 'before'\n"
	for _, tc := range []struct {
		name, input, expected string
		scripted              bool
	}{
		{"cancel", "1\nprovider.model\nafter\nn\n0\n", fixture, false},
		{"partial", "1\nprovider.model\nafter\ny", fixture, false},
		{"reject", "1\nlimits.max_steps\n0\ny\n0\n", fixture, false},
		{"confirm", "1\nprovider.model\nafter\nYES\n0\n", strings.Replace(fixture, "before", "after", 1), false},
		{"scripted", "", strings.Replace(fixture, "before", "after", 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeCheckConsoleConfig(t, fixture)
			args := []string{"config"}
			if tc.scripted {
				args = append(args, "set", "provider.model", "after")
			}
			out, stderr, err := execute(t, path, tc.input, !tc.scripted, args...)
			if err != nil || (stderr != "") != (tc.name == "reject") {
				t.Fatalf("out=%q stderr=%q err=%v", out, stderr, err)
			}
			if tc.name == "cancel" && !strings.Contains(out, "Cancelled; no changes saved.") {
				t.Fatal("missing cancellation")
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != tc.expected {
				t.Fatalf("config=%q err=%v", got, err)
			}
		})
	}
}
