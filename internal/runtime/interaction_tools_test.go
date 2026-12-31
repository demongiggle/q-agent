package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"q-agent/internal/llm"
	"q-agent/internal/platform"
	"q-agent/internal/state"
)

type interactionSink struct {
	confirmSink
	reaction platform.Message
}

func (s *interactionSink) SendQuestion(ctx context.Context, m platform.Message, text string, k *platform.InlineKeyboard) (int64, error) {
	return m.MessageID + 10, nil
}
func (s *interactionSink) React(_ context.Context, m platform.Message, _ string) error {
	s.reaction = m
	return nil
}

func waitQuestion(t *testing.T, r *Runtime, m platform.Message) question {
	t.Helper()
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		r.mu.Lock()
		if q := r.questions[m.WorkspaceKey()]; q != nil && q.parked {
			copy := *q
			r.mu.Unlock()
			return copy
		}
		r.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	t.Fatal("question never parked")
	return question{}
}

func TestQuestionParallelAndReply(t *testing.T) {
	r, _, _ := fixture(t)
	r.Config.Limits.MaxConcurrent = 1
	r.Config.Limits.ToolDiscovery = "never"
	r.Sink = &interactionSink{}
	p := &learningToolProvider{replies: []llm.Message{
		{ToolCalls: []llm.ToolCall{discoveryCall("ask_user", `{"text":"哪個月份？"}`)}},
		{ToolCalls: []llm.ToolCall{discoveryCall("send_buttons", `{"text":"格式？","choices":["CSV","PDF"]}`)}},
		{Content: "收到月份"},
		{Content: "收到格式"},
	}}
	r.Providers = func(state.Conversation) (llm.Provider, error) { return p, nil }
	ctx := t.Context()
	a, b := input(1, -10, 7, 1, "報表"), input(2, -20, 3, 2, "輸出")
	a.MessageID = 100
	b.MessageID = 200
	must(t, r.Handle(ctx, a))
	qa := waitQuestion(t, r, a)
	must(t, r.Handle(ctx, b))
	qb := waitQuestion(t, r, b)
	r.mu.Lock()
	status := r.statusLocked(a)
	r.mu.Unlock()
	if !strings.Contains(status, "2 paused for questions") || !strings.Contains(status, "Active tasks: 0/1") {
		t.Fatal(status)
	}
	reply := a
	reply.ReplyTo = &platform.ReplyContext{MessageID: qa.message, Text: questionPrefix + "哪個月份？", FromSelf: true}
	reply.Text = "三月"
	for i := range 4 {
		bad := reply
		bad.UpdateID = int64(i + 3)
		switch i {
		case 0:
			bad.UserID++
		case 1:
			bad.TopicID++
		case 2:
			bad.ChatID = b.ChatID
		case 3:
			bad.Text = "api_key=bad"
		}
		must(t, r.Handle(ctx, bad))
	}
	reply.UpdateID = 7
	must(t, r.Handle(ctx, reply))
	click := b
	click.CallbackID = "button"
	click.MessageID = qb.message
	click.CallbackData = "question:" + qb.token + ":pick:1"
	for i := range 5 {
		bad := click
		bad.UpdateID = int64(i + 8)
		switch i {
		case 0:
			bad.UserID++
		case 1:
			bad.TopicID++
		case 2:
			bad.MessageID++
		case 3:
			bad.CallbackData = "question:" + qa.token + ":pick:0"
		case 4:
			bad.CallbackData = "question:" + qb.token + ":pick:9"
		}
		must(t, r.Handle(ctx, bad))
	}
	for i := range 2 {
		click.UpdateID = int64(i + 13)
		must(t, r.Handle(ctx, click))
	}
	r.Wait()
	if len(p.requests) != 4 {
		t.Fatal("unexpected provider calls", len(p.requests))
	}
	seen := map[string]int{}
	for _, req := range p.requests[2:] {
		for _, msg := range req.Messages {
			if msg.Role == "tool" && msg.Untrusted {
				for _, answer := range []string{"三月", "PDF"} {
					if strings.Contains(msg.Content, answer) {
						seen[answer]++
					}
				}
			}
		}
	}
	if seen["三月"] != 1 || seen["PDF"] != 1 || len(r.questions) != 0 {
		t.Fatal(seen)
	}
}

func TestQuestionTimeoutCancelAndRestart(t *testing.T) {
	r, _, _ := fixture(t)
	sink := &interactionSink{}
	r.Sink = sink
	m := input(1, 1, 0, 1, "job")
	m.MessageID = 42
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.active = map[string]task{m.WorkspaceKey(): {parent: t.Context(), ctx: ctx, cancel: cancel, user: 1, updateID: 1}}
	out, err := r.ask(ctx, sink, m, "when?", nil, time.Millisecond)
	must(t, err)
	if !strings.Contains(out, "expired") || len(r.questions) > 0 {
		t.Fatal(out)
	}
	done := make(chan error, 1)
	go func() { _, err := r.ask(ctx, sink, m, "which?", []string{"a", "b"}, time.Minute); done <- err }()
	q := waitQuestion(t, r, m)
	must(t, r.Handle(t.Context(), input(2, 1, 0, 1, "/cancel")))
	if err := <-done; err != context.Canceled {
		t.Fatal(err)
	}
	if len(r.questions) > 0 {
		t.Fatal("pending question after cancel")
	}
	next, _, _ := fixture(t)
	next.Sink = sink
	m.CallbackID = "stale"
	m.CallbackData = "question:" + q.token + ":pick:0"
	m.MessageID = q.message
	must(t, next.Handle(t.Context(), m))
	if !strings.Contains(sink.answer, "過期") {
		t.Fatal(sink.answer)
	}
}

func TestInteractionLimitsAndAuthorization(t *testing.T) {
	u := uploadFixture(t)
	sink := &interactionSink{}
	u.runtime.Sink = sink
	u.owner.MessageID = 24
	call := func(name, raw, want string) {
		t.Helper()
		out, err := u.Execute(t.Context(), discoveryCall(name, raw))
		if want == "" {
			if err == nil {
				t.Fatal(name, out)
			}
			return
		}
		if err != nil || !strings.Contains(out, want) {
			t.Fatal(name, out, err)
		}
	}
	call("send_message", `{"text":"進度 <1>"}`, "queued")
	call("send_message", `{"text":"進度  <1>"}`, "duplicate")
	call("send_message", `{"text":"next"}`, "limited")
	call("send_message", `{"text":"api_key=bad"}`, "")
	call("send_message", `{"text":"foo","chat_id":1}`, "")
	call("ask_user", `{"text":"foo","choices":["A","B"]}`, "")
	call("send_buttons", `{"text":"foo","choices":["A","A"]}`, "")
	call("react_message", `{"emoji":"👍","message_id":1}`, "")
	call("react_message", `{"emoji":"👍"}`, "reacted")
	call("react_message", `{"emoji":"👀"}`, "limited")
	if sink.reaction.MessageID != 24 || sink.reaction.TopicID != u.owner.TopicID {
		t.Fatal("wrong reaction")
	}
	must(t, u.runtime.reply(u.owner, "final"))
	for _, want := range []string{"&lt;1&gt;", "final"} {
		item, ok := u.runtime.Store.Pending()
		if !ok || !strings.Contains(item.Parts[0], want) {
			t.Fatal(item)
		}
		must(t, u.runtime.Store.Delivered(item.ID))
	}
	for i := range 2 {
		u.interactive = i == 1
		if i == 1 {
			u.owner.ChatID = -999
		}
		for _, name := range interactionNames {
			if hasTool(u.Schemas(), name) {
				t.Fatal(name)
			}
			call(name, `{}`, "")
		}
	}
}
