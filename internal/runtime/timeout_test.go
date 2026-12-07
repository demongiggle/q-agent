package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"q-agent/internal/agent"
	"q-agent/internal/state"
)

func drainRuntimeReplies(t *testing.T, r *Runtime) []string {
	t.Helper()
	var texts []string
	for reply, ok := r.Store.Pending(); ok; reply, ok = r.Store.Pending() {
		texts = append(texts, strings.Join(reply.Parts, "\n"))
		must(t, r.Store.Delivered(reply.ID))
	}
	return texts
}

func TestChatTimeoutSettingsPersistenceIsolationAndReset(t *testing.T) {
	r, _, _ := fixture(t)
	ctx := context.Background()
	id := int64(0)
	send := func(text string) []string {
		t.Helper()
		id++
		must(t, r.Handle(ctx, input(id, -10, 7, 1, text)))
		r.Wait()
		return drainRuntimeReplies(t, r)
	}
	send("/task_timeout 20m")
	send("/shell_timeout 90s")
	m := input(0, -10, 8, 1, "")
	raw, err := r.Store.ChatModel(m.WorkspaceKey())
	must(t, err)
	if raw.TaskTimeout != "20m" || raw.ShellTimeout != "90s" {
		t.Fatalf("raw timeouts: %+v", raw)
	}
	selected, err := r.chatModel(m)
	must(t, err)
	if selected.TaskTimeout != "20m" || selected.ShellTimeout != "90s" {
		t.Fatalf("resolved timeouts: %+v", selected)
	}
	task, shell := r.chatTimeoutDurations(m)
	if task != 20*time.Minute || shell != 90*time.Second {
		t.Fatalf("durations: %s %s", task, shell)
	}
	status := r.statusLocked(m)
	if !strings.Contains(status, "Task timeout: 20m") || !strings.Contains(status, "Shell timeout: 90s") {
		t.Fatalf("status ignored timeout overrides: %s", status)
	}
	other, err := r.chatModel(input(0, -20, 0, 1, ""))
	must(t, err)
	if other.TaskTimeout != r.Config.Limits.TaskTimeout || other.ShellTimeout != r.Config.Limits.ShellTimeout {
		t.Fatalf("override leaked across chats: %+v", other)
	}
	// Another settings write and /new keep both timeouts.
	send("/max_steps 12")
	send("/new")
	selected, err = r.chatModel(m)
	must(t, err)
	if selected.TaskTimeout != "20m" || selected.ShellTimeout != "90s" {
		t.Fatalf("settings persisted: %+v", selected)
	}
	// A store reopen simulates restart.
	r.Store, err = state.Open(r.Config.StateDir, nil)
	must(t, err)
	selected, err = r.chatModel(m)
	must(t, err)
	if selected.TaskTimeout != "20m" || selected.ShellTimeout != "90s" {
		t.Fatalf("restart lost timeouts: %+v", selected)
	}
	// Default clears only that override and follows the global setting.
	r.Config.Limits.TaskTimeout = "7m"
	r.Config.Limits.ShellTimeout = "3m"
	send("/task_timeout default")
	send("/shell_timeout default")
	selected, err = r.chatModel(m)
	must(t, err)
	if selected.TaskTimeout != "7m" || selected.ShellTimeout != "3m" {
		t.Fatalf("default did not follow config: %+v", selected)
	}
	// Bare commands report the effective values without invoking the model.
	send("/task_timeout 30m")
	texts := send("/task_timeout")
	if !containsAny(texts, "Task timeout: 30m") {
		t.Fatalf("bare task timeout missing: %q", texts)
	}
	texts = send("/shell_timeout")
	if !containsAny(texts, "Shell timeout: 3m") {
		t.Fatalf("bare shell timeout missing: %q", texts)
	}
	// /settings reset clears the persisted overrides.
	send("/settings reset")
	raw, err = r.Store.ChatModel(m.WorkspaceKey())
	must(t, err)
	if raw.TaskTimeout != "" || raw.ShellTimeout != "" {
		t.Fatalf("reset retained timeouts: %+v", raw)
	}
}

func containsAny(texts []string, want string) bool {
	for _, text := range texts {
		if strings.Contains(text, want) {
			return true
		}
	}
	return false
}

func TestChatTimeoutSettingsRejectInvalidBusyAndUnauthorized(t *testing.T) {
	r, _, p := fixture(t)
	ctx := context.Background()
	m := input(1, -10, 0, 1, "/task_timeout 10m")
	must(t, r.Handle(ctx, m))
	m.UpdateID++
	m.Text = "/shell_timeout 45s"
	must(t, r.Handle(ctx, m))
	for _, text := range []string{
		"/task_timeout 0", "/task_timeout -1s", "/task_timeout 1.5",
		"/task_timeout nope", "/task_timeout 1d", "/task_timeout 5m extra",
		"/shell_timeout 0", "/shell_timeout nope", "/shell_timeout 2m extra",
	} {
		m.UpdateID++
		m.Text = text
		must(t, r.Handle(ctx, m))
	}
	m.UpdateID++
	m.Text = "/task_timeout 20m"
	r.active = map[string]task{m.WorkspaceKey(): {topic: 7}}
	must(t, r.Handle(ctx, m))
	delete(r.active, m.WorkspaceKey())
	origKey := m.WorkspaceKey()
	m.UpdateID++
	m.ChatID = -99
	m.UserID = 999
	m.Text = "/shell_timeout 99s"
	must(t, r.Handle(ctx, m))
	raw, err := r.Store.ChatModel(origKey)
	must(t, err)
	if raw.TaskTimeout != "10m" || raw.ShellTimeout != "45s" {
		t.Fatalf("invalid change saved: %+v", raw)
	}
	if len(p.requests) != 0 {
		t.Fatal("timeout command invoked model")
	}
}

func TestChatTaskTimeoutAppliesToNextTask(t *testing.T) {
	r, _, p := fixture(t)
	r.Config.Limits.TaskTimeout = "1h"
	ctx := context.Background()
	must(t, r.Handle(ctx, input(1, -10, 7, 1, "/task_timeout 150ms")))
	p.block = true
	p.started = make(chan struct{}, 1)
	start := time.Now()
	must(t, r.Handle(ctx, input(2, -10, 7, 1, "work")))
	select {
	case <-p.started:
	case <-time.After(2 * time.Second):
		t.Fatal("task never contacted provider")
	}
	done := make(chan struct{})
	go func() {
		r.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("task timeout override was not enforced")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("task ran too long: %s", elapsed)
	}
	if !containsAny(drainRuntimeReplies(t, r), "Task reached its deadline.") {
		t.Fatal("missing deadline reply")
	}
}

type shellTimeoutCapture struct {
	noTools
	timeout time.Duration
}

func (c *shellTimeoutCapture) SetShellTimeout(timeout time.Duration) { c.timeout = timeout }

func TestChatShellTimeoutAppliesToTaskRunner(t *testing.T) {
	r, _, _ := fixture(t)
	capture := &shellTimeoutCapture{}
	r.Tools = func(string) agent.Tools { return capture }
	ctx := context.Background()
	must(t, r.Handle(ctx, input(1, -10, 7, 1, "/shell_timeout 45s")))
	must(t, r.Handle(ctx, input(2, -10, 7, 1, "work")))
	r.Wait()
	if capture.timeout != 45*time.Second {
		t.Fatalf("runner shell timeout = %s", capture.timeout)
	}
}

func TestChatShellTimeoutAppliesToScheduledTask(t *testing.T) {
	r, _, _ := fixture(t)
	capture := &shellTimeoutCapture{}
	r.Tools = func(string) agent.Tools { return capture }
	ctx := context.Background()
	must(t, r.Handle(ctx, input(1, -10, 8, 1, "/shell_timeout 50s")))
	enqueue(t, r, input(0, -10, 8, 1, ""), "agent", time.Now())
	must(t, r.dispatchScheduled(ctx))
	r.Wait()
	if capture.timeout != 50*time.Second {
		t.Fatalf("scheduled runner shell timeout = %s", capture.timeout)
	}
}

func TestChatTimeoutCommandsSurviveBrokenProvider(t *testing.T) {
	r, _, _ := fixture(t)
	ctx := context.Background()
	m := input(1, -10, 7, 1, "/task_timeout 20m")
	must(t, r.Handle(ctx, m))
	m.UpdateID++
	m.Text = "/shell_timeout 45s"
	must(t, r.Handle(ctx, m))
	raw, err := r.Store.ChatModel(m.WorkspaceKey())
	must(t, err)
	raw.Provider = "gone"
	raw.ProviderPinned = true
	must(t, r.Store.SetChatModel(m.WorkspaceKey(), raw))
	// Status and bare commands need no provider resolution.
	if status := r.statusLocked(m); !strings.Contains(status, "Task timeout: 20m") || !strings.Contains(status, "Shell timeout: 45s") {
		t.Fatalf("status lost timeouts with broken provider: %s", status)
	}
	m.UpdateID++
	m.Text = "/task_timeout"
	must(t, r.Handle(ctx, m))
	m.UpdateID++
	m.Text = "/shell_timeout"
	must(t, r.Handle(ctx, m))
	// A timeout change still saves without resolving the stale provider.
	m.UpdateID++
	m.Text = "/shell_timeout 50s"
	must(t, r.Handle(ctx, m))
	raw, err = r.Store.ChatModel(m.WorkspaceKey())
	must(t, err)
	if raw.ShellTimeout != "50s" {
		t.Fatalf("timeout not saved: %+v", raw)
	}
	texts := drainRuntimeReplies(t, r)
	if !containsAny(texts, "Task timeout: 20m") || !containsAny(texts, "Shell timeout: 45s") || !containsAny(texts, "Settings saved") {
		t.Fatalf("unexpected replies: %q", texts)
	}
}

func TestChatTimeoutDurationsFallBackForInvalidConfig(t *testing.T) {
	r, _, _ := fixture(t)
	r.Config.Limits.TaskTimeout = "bogus"
	r.Config.Limits.ShellTimeout = ""
	task, shell := r.chatTimeoutDurations(input(0, -10, 0, 1, ""))
	if task != 5*time.Minute || shell != 2*time.Minute {
		t.Fatalf("fallback durations: %s %s", task, shell)
	}
	status := r.statusLocked(input(0, -10, 0, 1, ""))
	if !strings.Contains(status, "Task timeout: 5m") || !strings.Contains(status, "Shell timeout: 2m") {
		t.Fatalf("fallback status: %s", status)
	}
}
