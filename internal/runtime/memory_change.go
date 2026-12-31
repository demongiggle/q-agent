package runtime

import (
	"context"
	"crypto/rand"
	"fmt"
	"html"
	"strings"
	"time"
	"unicode"

	"q-agent/internal/llm"
	"q-agent/internal/platform"
	"q-agent/internal/redaction"
	"q-agent/internal/state"
	"q-agent/internal/trust"
)

const (
	memorySaveName   = "memory_save"
	memoryUpdateName = "memory_update"
	memoryDeleteName = "memory_delete"
)

type memorySink interface {
	modelSink
	SendKeyboard(context.Context, platform.Message, string, *platform.InlineKeyboard) error
}

type memoryProposal struct {
	token   string
	topic   int64
	expires time.Time
	change  state.MemoryChange
}

func (t *memoryTools) canPropose() bool {
	_, ok := t.runtime.Sink.(memorySink)
	return ok && t.enabled() && t.owner.ChatID > 0
}

func memoryActionLabel(action string) string {
	return map[string]string{"save": "新增", "update": "修改", "delete": "刪除"}[action]
}

func memoryChangeSchemas() []llm.Tool {
	id := map[string]any{"type": "string", "description": "Exact ID returned by memory_search during this task"}
	content := map[string]any{"type": "string", "description": "One concise, single-line note in the user's language, up to 2000 UTF-8 bytes"}
	return []llm.Tool{
		{Name: memorySaveName, Description: "Propose saving one explicitly requested lasting fact. Requires user confirmation in Telegram.", Parameters: object(map[string]any{"content": content, "kind": map[string]any{"type": "string", "enum": []string{"fact", "preference", "project", "decision", "lesson"}}}, "content")},
		{Name: memoryUpdateName, Description: "Propose correcting one existing note, preserving its kind and pin. Requires user confirmation in Telegram.", Parameters: object(map[string]any{"id": id, "content": content}, "id", "content")},
		{Name: memoryDeleteName, Description: "Propose forgetting one specific saved note. Requires user confirmation in Telegram.", Parameters: object(map[string]any{"id": id}, "id")},
	}
}

func (t *memoryTools) propose(ctx context.Context, call llm.ToolCall) (string, error) {
	if !t.canPropose() {
		return "", fmt.Errorf("memory edits unavailable")
	}
	// Keep this exchange out of the digest even for invalid or cancelled
	// requests. Otherwise the proposal itself could become a saved note.
	t.editAttempted = true
	if t.proposed {
		return "", fmt.Errorf("only one memory proposal per turn")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	c := state.MemoryChange{Action: strings.TrimPrefix(call.Name, "memory_")}
	switch call.Name {
	case memorySaveName:
		args := struct {
			Content string `json:"content"`
			Kind    string `json:"kind"`
		}{Kind: "fact"}
		if err := decodeArguments(call.Arguments, &args); err != nil {
			return "", err
		}
		c.Content, c.Kind = args.Content, args.Kind
	case memoryUpdateName:
		var args struct {
			ID      string `json:"id"`
			Content string `json:"content"`
		}
		if err := decodeArguments(call.Arguments, &args); err != nil {
			return "", err
		}
		c.Content, c.ID = args.Content, args.ID
	case memoryDeleteName:
		var args struct {
			ID string `json:"id"`
		}
		if err := decodeArguments(call.Arguments, &args); err != nil {
			return "", err
		}
		c.ID = args.ID
	}
	r := t.runtime
	c.Content = strings.TrimSpace(c.Content)
	if strings.IndexFunc(c.Content, func(ch rune) bool { return unicode.IsControl(ch) || unicode.Is(unicode.Cf, ch) }) >= 0 || trust.Suspicious(c.Content) || strings.Contains(c.Content, redaction.Marker) || r.Options.Redaction.ContainsSecret(c.Content) {
		return "", fmt.Errorf("unsafe or sensitive memory content")
	}
	key := t.owner.WorkspaceKey()
	mem, err := r.Store.LoadMemory(key)
	if err != nil {
		return "", fmt.Errorf("cannot load memory")
	}
	if c.Action != "save" {
		rev, ok := t.found[c.ID]
		if !ok || rev != mem.Revision {
			return "", state.ErrMemoryConflict
		}
	}
	c.Epoch, c.Revision = mem.Epoch, mem.Revision
	idx, err := mem.ValidateMemoryChange(key, c, time.Now(), r.Config.Memory.MaxBytes)
	if err != nil {
		return "", err
	}
	title := memoryActionLabel(c.Action)
	preview := "<b>確認" + title + "長期記憶？</b>\n"
	if idx >= 0 {
		e := mem.Entries[idx]
		if len(e.Text) > 2000 || r.Options.Redaction.ContainsSecret(e.Text) {
			return "", fmt.Errorf("cannot safely preview the entire note")
		}
		preview += "原文（" + state.NormalizeMemoryKind(e.Kind) + "）\n<pre>" + html.EscapeString(e.Text) + "</pre>\n"
	} else {
		preview += "類別 " + c.Kind + "\n"
	}
	if c.Content != "" {
		preview += "新內容\n<pre>" + html.EscapeString(c.Content) + "</pre>\n"
	}
	preview += "10 分鐘內按下確認才會生效。"
	token := rand.Text()
	kb := &platform.InlineKeyboard{Rows: [][]platform.InlineButton{{
		{Text: "確認" + title, Data: "memory:" + token + ":apply:0"},
		{Text: "取消", Data: "memory:" + token + ":cancel:0"},
	}}}
	r.mu.Lock()
	if r.memoryProposals == nil {
		r.memoryProposals = make(map[string]memoryProposal)
	}
	r.memoryProposals[key] = memoryProposal{token, t.owner.TopicID, time.Now().Add(10 * time.Minute), c}
	r.mu.Unlock()
	// Deliver directly. A durable outbox must not retain the preview of
	// deleted text or replay a confirmation after restart.
	if err := r.Sink.(memorySink).SendKeyboard(ctx, t.owner, preview, kb); err != nil {
		r.mu.Lock()
		if r.memoryProposals[key].token == token {
			delete(r.memoryProposals, key)
		}
		r.mu.Unlock()
		return "", fmt.Errorf("could not deliver confirmation")
	}
	t.proposed = true
	return "Confirmation sent. Tell the user to use the Telegram buttons. Do not claim the change has been applied.", nil
}

func (r *Runtime) handleMemoryCallback(ctx context.Context, m platform.Message, parts []string) error {
	sink, ok := r.Sink.(memorySink)
	if !ok || m.ChatID <= 0 || !r.allowed(m) || !r.Config.Memory.Enabled {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	key := m.WorkspaceKey()
	r.mu.Lock()
	p, ok := r.memoryProposals[key]
	valid := ok && !r.closed && p.topic == m.TopicID && p.token == parts[1] && parts[3] == "0" && (parts[2] == "apply" || parts[2] == "cancel")
	if valid {
		delete(r.memoryProposals, key)
	}
	r.mu.Unlock()
	if !valid {
		return sink.AnswerCallback(ctx, m.CallbackID, "這項操作已失效。")
	}
	answer := "已取消，未變更長期記憶。"
	if time.Now().After(p.expires) {
		answer = "確認已逾時，請重新提出要求。"
	} else if parts[2] == "apply" {
		now := time.Now().In(memoryLocation(r.Config.Memory.Timezone))
		if err := r.Store.ApplyMemoryChange(key, p.change, m.UserID, now, r.Config.Memory.MaxBytes); err != nil {
			answer = "無法確認變更，請用 /memory 檢查後再試。"
			r.report(err)
		} else {
			answer = "已" + memoryActionLabel(p.change.Action) + "長期記憶。"
		}
	}
	r.report(sink.AnswerCallback(ctx, m.CallbackID, answer))
	return sink.EditModels(ctx, m, answer, nil)
}
