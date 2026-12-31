package runtime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"q-agent/internal/llm"
	"q-agent/internal/platform"
)

const approvalName = "request_approval"

type approvalSink interface {
	modelSink
	SendKeyboard(context.Context, platform.Message, string, *platform.InlineKeyboard) error
}

// Only trusted adapters can construct an action. Capture validated arguments
// by value, never a mutable tool call or a model-supplied continuation.
type approvalAction struct {
	decision         chan string
	preview, confirm string
	apply            func(context.Context) (string, error)
}

type pendingApproval struct {
	decision          chan string
	token             string
	user, topic, task int64
	expires           time.Time
	timer             *time.Timer
	apply             func(context.Context) (string, error)
}

func approvalSchema() llm.Tool {
	return llm.Tool{Name: approvalName, Description: "Request one Telegram confirmation instead of calling the named memory tool. Use the same arguments. Only the user's button executes the change.", Parameters: object(map[string]any{
		"action":    map[string]any{"type": "string", "enum": []string{memorySaveName, memoryUpdateName, memoryDeleteName}},
		"arguments": map[string]any{"type": "object", "additionalProperties": true, "description": "For save: content and optional kind. For update: id and content. For delete: id. Get id from memory_search."},
	}, "action", "arguments")}
}

func (t *memoryTools) requestApproval(ctx context.Context, call llm.ToolCall) (string, error) {
	var args struct {
		Action    string          `json:"action"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if !t.canPropose() {
		return "", fmt.Errorf("approval unavailable")
	}
	t.editAttempted = true
	if len(call.Arguments) > 16<<10 || decodeArguments(call.Arguments, &args) != nil {
		return "", fmt.Errorf("invalid or unavailable approval request")
	}
	switch args.Action {
	case memorySaveName, memoryUpdateName, memoryDeleteName:
		return t.propose(ctx, llm.ToolCall{Name: args.Action, Arguments: args.Arguments})
	default:
		return "", fmt.Errorf("unsupported approval action")
	}
}

// Keep at most one confirmation per workspace. Do not persist previews,
// callbacks or authorization across restarts.
func (r *Runtime) sendApproval(ctx context.Context, owner platform.Message, a approvalAction) error {
	sink, ok := r.Sink.(approvalSink)
	if !ok || !r.allowed(owner) || ctx.Err() != nil || (a.apply == nil) == (a.decision == nil) {
		return fmt.Errorf("approval unavailable")
	}
	key := owner.WorkspaceKey()
	token := rand.Text()
	data := "approval:" + token + ":"
	task := strconv.FormatInt(owner.UpdateID, 10)
	kb := &platform.InlineKeyboard{Rows: [][]platform.InlineButton{{
		{Text: a.confirm, Data: data + "apply:" + task},
		{Text: "取消", Data: data + "cancel:" + task},
	}}}
	const ttl = 10 * time.Minute
	p := pendingApproval{token: token, user: owner.UserID, topic: owner.TopicID, task: owner.UpdateID, expires: time.Now().Add(ttl)}
	r.mu.Lock()
	if r.closed || ctx.Err() != nil {
		r.mu.Unlock()
		return fmt.Errorf("approval unavailable")
	}
	if r.approvals == nil {
		r.approvals = make(map[string]pendingApproval)
	}
	r.dropApprovalLocked(key)
	p.timer = time.AfterFunc(ttl, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.approvals[key].token == token {
			r.dropApprovalLocked(key)
		}
	})
	r.approvals[key] = p
	r.mu.Unlock()

	err := sink.SendKeyboard(ctx, owner, a.preview+"\n10 分鐘內按下確認才會生效。", kb)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.approvals[key].token != token {
		return fmt.Errorf("approval expired or replaced")
	}
	if err != nil || ctx.Err() != nil {
		r.dropApprovalLocked(key)
		return fmt.Errorf("could not deliver confirmation")
	}
	// Arm only after successful delivery.
	p.apply = a.apply
	p.decision = a.decision
	r.approvals[key] = p
	return nil
}

func (r *Runtime) dropApprovalLocked(key string) {
	if p, ok := r.approvals[key]; ok {
		p.timer.Stop()
		if p.decision != nil {
			close(p.decision)
		}
		delete(r.approvals, key)
	}
}

func (r *Runtime) handleApprovalCallback(ctx context.Context, m platform.Message, parts []string) error {
	sink, ok := r.Sink.(approvalSink)
	if !ok || m.CallbackID == "" || !r.allowed(m) || ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	key := m.WorkspaceKey()
	r.mu.Lock()
	p, ok := r.approvals[key]
	valid := ok && !r.closed && (p.apply != nil || p.decision != nil) &&
		p.user == m.UserID && p.topic == m.TopicID && p.token == parts[1] &&
		strconv.FormatInt(p.task, 10) == parts[3] && (parts[2] == "apply" || parts[2] == "cancel")
	expired := !time.Now().Before(p.expires)
	if valid {
		if p.decision != nil && !expired && parts[2] == "apply" {
			p.decision <- "approved"
		}
		r.dropApprovalLocked(key)
	}
	r.mu.Unlock()
	if !valid {
		return sink.AnswerCallback(ctx, m.CallbackID, "這項操作已失效。")
	}
	answer := "已取消，未執行操作。"
	if expired {
		answer = "確認已逾時，請重新提出要求。"
	} else if parts[2] == "apply" && p.decision != nil {
		answer = "已確認，請等待任務回報結果。"
	} else if parts[2] == "apply" {
		var err error
		answer, err = p.apply(ctx)
		if err != nil {
			answer = "無法確認執行結果，請先核對再重新提出要求。"
			r.report(fmt.Errorf("approved operation failed"))
		}
	}
	r.report(sink.AnswerCallback(ctx, m.CallbackID, answer))
	return sink.EditModels(ctx, m, answer, nil)
}
