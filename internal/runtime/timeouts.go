package runtime

import (
	"time"

	"q-agent/internal/platform"
	"q-agent/internal/state"
)

// Timeout defaults used only when programmatic configuration bypasses
// config validation and leaves limits.task_timeout or limits.shell_timeout
// invalid. Production startup rejects those values before Runtime exists.
const (
	fallbackTaskTimeout  = "5m"
	fallbackShellTimeout = "2m"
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
	if !positiveDuration(selected.TaskTimeout) {
		selected.TaskTimeout = fallbackTaskTimeout
	}
	if !positiveDuration(selected.ShellTimeout) {
		selected.ShellTimeout = r.Config.Limits.ShellTimeout
	}
	if !positiveDuration(selected.ShellTimeout) {
		selected.ShellTimeout = fallbackShellTimeout
	}
	return selected
}

// chatTimeoutSettings resolves timeout settings without touching provider
// configuration. Status and the timeout commands must keep working even when
// the chat's provider override no longer resolves.
func (r *Runtime) chatTimeoutSettings(m platform.Message) state.ChatModel {
	selected, err := r.Store.ChatModel(m.WorkspaceKey())
	if err != nil {
		selected = state.ChatModel{}
	}
	return r.applyTimeoutDefaults(selected)
}

// chatTimeoutDurations resolves the effective task budget and shell window for
// one chat. Task admission and tool setup use the same values so a command
// changes both consistently for the next task.
func (r *Runtime) chatTimeoutDurations(m platform.Message) (time.Duration, time.Duration) {
	selected := r.chatTimeoutSettings(m)
	task, err := time.ParseDuration(selected.TaskTimeout)
	if err != nil || task <= 0 {
		task, _ = time.ParseDuration(fallbackTaskTimeout)
	}
	shell, err := time.ParseDuration(selected.ShellTimeout)
	if err != nil || shell <= 0 {
		shell, _ = time.ParseDuration(fallbackShellTimeout)
	}
	return task, shell
}

// saveChatTimeoutLocked validates and stores one chat-wide timeout override.
// The caller holds mu and has already rejected busy or queued chats. Timeout
// changes do not resolve providers, so they remain usable when a provider
// override is stale.
func (r *Runtime) saveChatTimeoutLocked(m platform.Message, raw state.ChatModel, command, value string) error {
	if value != "default" && !positiveDuration(value) {
		if command == "/task_timeout" {
			return r.reply(m, "Use /task_timeout <positive duration> (for example 10m) or /task_timeout default.")
		}
		return r.reply(m, "Use /shell_timeout <positive duration> (for example 30s) or /shell_timeout default.")
	}
	field := &raw.TaskTimeout
	if command == "/shell_timeout" {
		field = &raw.ShellTimeout
	}
	if value == "default" {
		*field = ""
	} else {
		*field = value
	}
	if err := r.Store.SetChatModel(m.WorkspaceKey(), raw); err != nil {
		return err
	}
	return r.reply(m, "Settings saved for this entire chat (all topics).\n"+r.statusLocked(m))
}
