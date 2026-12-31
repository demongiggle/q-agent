package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"q-agent/internal/platform"
	"q-agent/internal/redaction"
)

type failedApprovalSink struct{ confirmSink }

func (s *failedApprovalSink) SendKeyboard(ctx context.Context, m platform.Message, text string, k *platform.InlineKeyboard) error {
	s.keyboard = k
	return errors.New("delivery uncertain")
}

func TestApprovalBinding(t *testing.T) {
	r, _, _ := fixture(t)
	ctx := t.Context()
	sink := &confirmSink{}
	r.Sink = sink
	owner := input(12, 1, 0, 1, "")
	request := func(id int64, note string) string {
		m := owner
		m.UpdateID = id
		tools := &memoryTools{scheduleTools: &scheduleTools{runtime: r, owner: m, base: noTools{}}, interactive: true}
		if !hasTool(tools.Schemas(), approvalName) {
			t.Fatal("missing schema")
		}
		call := discoveryCall(approvalName, `{"action":"memory_save","arguments":{"content":"`+note+`"}}`)
		result, err := tools.Execute(ctx, call)
		must(t, err)
		clear(call.Arguments)
		if !strings.Contains(sink.text, note) || strings.Contains(result, "approval:") {
			t.Fatal("bad preview or leaked callback")
		}
		return sink.keyboard.Rows[0][0].Data
	}
	check := func(want string) {
		mem, err := r.Store.LoadMemory(owner.WorkspaceKey())
		must(t, err)
		if want == "" && len(mem.Entries) == 0 {
			return
		}
		if want == "" || len(mem.Entries) != 1 || mem.Entries[0].Text != want || len(mem.Operations) != 1 {
			t.Fatal("unexpected mutation")
		}
	}
	cancelled := request(10, "取消")
	must(t, r.Handle(ctx, input(11, 1, 0, 1, "/cancel")))
	click := owner
	click.CallbackID, click.CallbackData = "cancelled", cancelled
	must(t, r.handleCallback(ctx, click))
	check("")
	old := request(12, "舊內容")
	current := request(13, "新內容")
	m := owner
	m.CallbackID = "click"
	for _, data := range []string{old, strings.Replace(current, ":13", ":12", 1), strings.Replace(current, "approval:", "models:", 1), "approval:fake:apply:13"} {
		m.CallbackData = data
		must(t, r.handleCallback(ctx, m))
		check("")
	}
	m.CallbackData = current
	m.TopicID = 9
	must(t, r.handleCallback(ctx, m))
	m.TopicID = 0
	m.UserID = 2
	must(t, r.handleCallback(ctx, m))
	r.Config.Telegram.AllowedUsers = []int64{1, 2}
	m.ChatID = 2
	must(t, r.handleCallback(ctx, m))
	m.ChatID, m.UserID = 1, 1
	restarted, _, _ := fixture(t)
	restarted.Sink = sink
	restarted.Store = r.Store
	must(t, restarted.handleCallback(ctx, m))
	check("")
	must(t, r.handleCallback(ctx, m))
	must(t, r.handleCallback(ctx, m))
	check("新內容")
}

func TestApprovalDenials(t *testing.T) {
	r, _, _ := fixture(t)
	sink := &confirmSink{}
	r.Sink = sink
	owner := input(12, 1, 0, 1, "")
	tools := &memoryTools{scheduleTools: &scheduleTools{runtime: r, owner: owner, base: noTools{}}, interactive: true}
	ctx := t.Context()
	policy, err := redaction.New(redaction.Config{}, []string{"secret-example-value"})
	must(t, err)
	r.Options.Redaction = policy
	for _, raw := range []string{
		`{"action":"shell","arguments":{}}`,
		`{"action":"memory_save","arguments":{"content":"unsafe"},"approved":true}`,
		`{"action":"memory_save","arguments":{"content":"unsafe","token":"fake"}}`,
		`{"action":"memory_save","arguments":{"content":"secret-example-value"}}`,
		`{"action":"request_approval","arguments":{}}`,
	} {
		if _, err := tools.Execute(ctx, discoveryCall(approvalName, raw)); err == nil || sink.keyboard != nil {
			t.Fatal("invalid proposal")
		}
	}
	call := discoveryCall(approvalName, `{"action":"memory_save","arguments":{"content":"note"}}`)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := tools.Execute(cancelled, call); err == nil {
		t.Fatal("cancelled")
	}
	tools.interactive = false
	if _, err := tools.Execute(ctx, call); err == nil || hasTool(tools.Schemas(), approvalName) {
		t.Fatal("background approval")
	}
	tools.interactive = true
	failed := &failedApprovalSink{}
	r.Sink = failed
	if _, err := tools.Execute(ctx, call); err == nil {
		t.Fatal("failed delivery")
	}
	owner.CallbackID = "click"
	owner.CallbackData = failed.keyboard.Rows[0][0].Data
	must(t, r.handleCallback(ctx, owner))
	r.Sink = sink
	_, err = tools.Execute(ctx, call)
	must(t, err)
	owner.CallbackData = sink.keyboard.Rows[0][0].Data
	r.Config.Memory.Enabled = false
	must(t, r.handleCallback(ctx, owner))
	r.Config.Memory.Enabled = true
	must(t, r.handleCallback(ctx, owner))
	mem, err := r.Store.LoadMemory(owner.WorkspaceKey())
	must(t, err)
	if len(mem.Entries) != 0 {
		t.Fatal("unauthorized mutation")
	}
}
