package runtime

import (
	"time"

	"q-agent/internal/platform"
	"q-agent/internal/state"
)

// positiveDuration reports whether s is a valid positive Go duration.
func positiveDuration(s string) bool {
	d, err := time.ParseDuration(s)
	return err == nil && d > 0
}

// shellTimeoutSetter is implemented by host and sandbox runners. The runtime
// sets the per-chat window on the task's fresh runner before wrapping it.
type shellTimeoutSetter interface {
	SetShellTimeout(time.Duration)
}

// applyTimeoutDefaults replaces empty or malformed per-chat timeout overrides
// with the configured global limits. Chat overrides are validated when written,
// so a malformed value can only arrive through a manually edited state file.
func (r *Runtime) applyTimeoutDefaults(selected state.ChatModel) state.ChatModel {
	if !positiveDuration(selected.TaskTimeout) {
		selected.TaskTimeout = r.Config.Limits.TaskTimeout
	}
	if !positiveDuration(selected.ShellTimeout) {
		selected.ShellTimeout = r.Config.Limits.ShellTimeout
	}
	return selected
}

// chatTimeoutDurations resolves the effective task budget and shell window for
// one chat. Task admission and tool setup use the same values so a command
// changes both consistently for the next task.
func (r *Runtime) chatTimeoutDurations(m platform.Message) (time.Duration, time.Duration) {
	selected, err := r.Store.ChatModel(m.WorkspaceKey())
	if err != nil {
		selected = state.ChatModel{}
	}
	selected = r.applyTimeoutDefaults(selected)
	task, _ := time.ParseDuration(selected.TaskTimeout)
	shell, _ := time.ParseDuration(selected.ShellTimeout)
	return task, shell
}
