package runtime

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"
	"unicode"

	"q-agent/internal/llm"
	"q-agent/internal/redaction"
	"q-agent/internal/state"
	"q-agent/internal/trust"
)

const (
	memorySaveName   = "memory_save"
	memoryUpdateName = "memory_update"
	memoryDeleteName = "memory_delete"
)

func (t *memoryTools) canPropose() bool {
	_, ok := t.runtime.Sink.(approvalSink)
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
	actor := t.owner.UserID
	err = r.sendApproval(ctx, t.owner, approvalAction{
		preview: preview + "範圍為本私人聊天室的單筆長期記憶。",
		confirm: "確認" + title,
		apply: func(ctx context.Context) (string, error) {
			if ctx.Err() != nil || !r.Config.Memory.Enabled || r.Options.Redaction.ContainsSecret(c.Content) {
				return "", fmt.Errorf("memory edit unavailable")
			}
			now := time.Now().In(memoryLocation(r.Config.Memory.Timezone))
			if err := r.Store.ApplyMemoryChange(key, c, actor, now, r.Config.Memory.MaxBytes); err != nil {
				return "", err
			}
			return "已" + memoryActionLabel(c.Action) + "長期記憶。", nil
		},
	})
	if err != nil {
		return "", err
	}
	t.proposed = true
	return "Confirmation sent. Tell the user to use the Telegram buttons. Do not claim the change has been applied.", nil
}
