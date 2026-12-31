package runtime

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"q-agent/internal/state"
)

func TestTaskToolRecovery(t *testing.T) {
	u := uploadFixture(t)
	base := &discoveryBase{}
	u.base = base
	tools := &taskTools{viewTools: &viewTools{uploadTools: u}}
	sink := &confirmSink{}
	u.runtime.Sink = sink
	ctx := t.Context()
	exec := func(name, raw string) string {
		t.Helper()
		out, err := tools.Execute(ctx, discoveryCall(name, raw))
		must(t, err)
		return out
	}
	deny := func(name, raw string) {
		t.Helper()
		if _, err := tools.Execute(ctx, discoveryCall(name, raw)); err == nil {
			t.Fatal("unexpected success", name)
		}
	}
	const create = `{"title":"report","steps":[{"text":"collect"},{"text":"send","depends_on":[1]}]}`
	exec("update_plan", create)
	id := tools.taskID
	args := func(revision int) string { return fmt.Sprintf(`{"id":"%s","revision":%d}`, id, revision) }
	if !strings.Contains(exec("task_list", "{}"), id) {
		t.Fatal("missing list")
	}
	exec("remote__post", `{"a":1,"b":2}`)
	tools.interrupt(context.DeadlineExceeded)
	s, err := state.Open(u.runtime.Config.StateDir, nil)
	must(t, err)
	u.runtime.Store = s
	u.taskID = ""
	tools = &taskTools{viewTools: &viewTools{uploadTools: u}}
	if !strings.Contains(exec("task_resume", args(2)), "executed") {
		t.Fatal("lost prior operation")
	}
	deny("remote__post", `{"b":2, "a":1}`)
	if len(base.calls) != 1 {
		t.Fatal("replayed")
	}
	exec("task_update", fmt.Sprintf(`{"id":"%s","revision":3,"step":1}`, id))
	must(t, s.BeginTaskEffect(u.owner, id, "remote__post", "interrupted"))
	deny("task_resume", fmt.Sprintf(`{"id":"%s","revision":4,"approved":true}`, id))
	exec("task_resume", args(4))
	deny("shell", `{"command":"repeat"}`)
	if sink.keyboard == nil {
		t.Fatal("missing review")
	}
	click := u.owner
	click.CallbackID = "check"
	click.CallbackData = sink.keyboard.Rows[0][0].Data
	must(t, u.runtime.handleCallback(ctx, click))
	must(t, u.runtime.handleCallback(ctx, click))
	if !strings.Contains(exec("task_resume", args(5)), "checked-skip") {
		t.Fatal("missing review")
	}
	exec("task_cancel", args(5))
	deny("task_resume", args(6))
	deny("remote__post", "{}")
}

func TestTaskToolsDiscoveryAndLock(t *testing.T) {
	u := uploadFixture(t)
	plans := &taskTools{viewTools: &viewTools{uploadTools: u}}
	d := &discoveryTools{learningTools: &learningTools{base: plans, runtime: u.runtime, owner: u.owner}}
	if !hasTool(d.Schemas(), "update_plan") || hasTool(d.Schemas(), "task_create") {
		t.Fatal("wrong catalog")
	}
	ctx := t.Context()
	_, err := d.Execute(ctx, discoveryCall(toolSearchName, `{"query":"task_create"}`))
	must(t, err)
	d.Schemas()
	_, err = d.Execute(ctx, discoveryCall(toolInvokeName, `{"name":"task_create","arguments":{"title":"report","steps":[{"text":"collect"}]}}`))
	must(t, err)
	if plans.taskID == "" {
		t.Fatal("not selected")
	}
	d.recalled = true
	if _, err := d.Execute(ctx, discoveryCall("update_plan", "{}")); err == nil {
		t.Fatal("research lock")
	}
	u.interactive = false
	if hasTool(plans.Schemas(), "update_plan") {
		t.Fatal("scheduled plan")
	}
	if _, err := plans.Execute(ctx, discoveryCall("task_list", "{}")); err == nil {
		t.Fatal("background access")
	}
}
