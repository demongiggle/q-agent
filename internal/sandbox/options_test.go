package sandbox

import (
	"testing"
	"time"
)

func TestRunnerSetShellTimeout(t *testing.T) {
	r := &Runner{Options: Options{ShellTimeout: time.Minute}}
	r.SetShellTimeout(45 * time.Second)
	if r.Options.ShellTimeout != 45*time.Second {
		t.Fatalf("shell timeout = %s", r.Options.ShellTimeout)
	}
	// A zero value must not erase the existing window.
	r.SetShellTimeout(0)
	if r.Options.ShellTimeout != 45*time.Second {
		t.Fatalf("zero overwrote shell timeout: %s", r.Options.ShellTimeout)
	}
}
