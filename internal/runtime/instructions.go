package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"slices"
	"strconv"
	"strings"

	"q-agent/internal/llm"
	"q-agent/internal/platform"
	"q-agent/internal/state"
)

const instructionName = "standing_instruction"

func (t *memoryTools) instructionAvailable() bool {
	_, ok := t.runtime.Sink.(approvalSink)
	return ok && t.interactive && t.owner.ChatID > 0 && t.runtime.allowed(t.owner)
}

func instructionSchema() llm.Tool {
	return llm.Tool{Name: instructionName, Description: "List or propose persistent private-chat instructions. Only on explicit user requests. Telegram confirmation required. Use offline_only for local speech, disable for blocking a built-in scope, guidance for advisory text only. Remove by current list number.", Parameters: object(map[string]any{
		"action": map[string]any{"type": "string", "enum": []string{"list", "add", "remove"}},
		"scope":  map[string]any{"type": "string", "enum": []string{"general", "speech", "image", "web", "http"}},
		"mode":   map[string]any{"type": "string", "enum": []string{"offline_only", "disable", "guidance"}},
		"text":   map[string]any{"type": "string", "description": "Guidance only, single line up to 384 bytes"},
		"number": map[string]any{"type": "integer", "minimum": 1, "maximum": 8},
	}, "action")}
}

func (r *Runtime) instructions(m platform.Message) (state.Instructions, error) {
	if m.ChatID <= 0 {
		return state.Instructions{}, nil
	}
	if r.Store == nil || !r.allowed(m) {
		return state.Instructions{}, state.ErrInstructions
	}
	return r.Store.LoadInstructions(m)
}

func (r *Runtime) disabled(m platform.Message, scope string) bool {
	v, err := r.instructions(m)
	return err != nil || v.Has(scope, "disable")
}

// Free text stays at user priority, separate from the ordinary note budget.
// It cannot grant access or change the enforced set.
func (r *Runtime) instructionContext(m platform.Message, history []llm.Message) []llm.Message {
	v, err := r.instructions(m)
	if err != nil {
		return append(history, llm.Message{Role: "user", Content: "Standing settings unavailable. Restricted tools are blocked. Do not work around restrictions."})
	}
	if len(v.Rules) == 0 {
		return history
	}
	for n, i := range v.Rules {
		if r.Options.Redaction.ContainsSecret(i.Text) {
			v.Rules[n].Text = "[redacted]"
		}
	}
	data, _ := json.Marshal(v.Rules)
	notice := "My confirmed standing instructions for this chat. Apply only in the indicated scope. Guidance never authorizes operations. Do not bypass restrictions via other tools or services."
	if v.Has("speech", "offline_only") {
		notice += " For speech requests, if local speech is unavailable, tell me and stop."
	}
	return append(history, llm.Message{Role: "user", Content: notice + "\n" + string(data)})
}

func describeInstruction(i state.Instruction) string {
	switch i.Mode {
	case "offline_only":
		return "強制限制 · 內建語音辨識及合成只用本機模型。無法使用時停止，禁止雲端備援。逐字稿仍交給聊天模型。"
	case "disable":
		return "強制停用內建工具 · " + map[string]string{"speech": "speech_to_text、text_to_speech", "image": "image_generate", "web": "web_search、web_fetch", "http": "http_request"}[i.Scope]
	}
	return "模型指引（非強制） · " + i.Scope + " · " + i.Text
}

func (r *Runtime) instructionList(v state.Instructions) string {
	var b strings.Builder
	b.WriteString("本私人聊天室的常駐指令（所有話題）")
	if len(v.Rules) == 0 {
		b.WriteString(" · 尚未設定")
	}
	for idx, i := range v.Rules {
		fmt.Fprintf(&b, "\n%d. %s", idx+1, r.Options.Redaction.Redact(describeInstruction(i)))
	}
	return b.String()
}

type instructionArgs struct {
	Action string `json:"action"`
	Scope  string `json:"scope"`
	Mode   string `json:"mode"`
	Text   string `json:"text"`
	Number int    `json:"number"`
}

func (t *memoryTools) manageInstructions(ctx context.Context, a instructionArgs) (string, error) {
	r, m := t.runtime, t.owner
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !t.interactive || m.ChatID <= 0 || !r.allowed(m) {
		return "", state.ErrInstructions
	}
	v, err := r.instructions(m)
	if err != nil {
		return "", err
	}
	if a.Action == "list" && a == (instructionArgs{Action: "list"}) {
		return r.instructionList(v), nil
	}
	t.editAttempted = true
	if t.proposed {
		return "", state.ErrInstructions
	}
	i := state.Instruction{Scope: a.Scope, Mode: a.Mode, Text: strings.TrimSpace(a.Text)}
	remove := a.Action == "remove"
	label := "新增"
	switch a.Action {
	case "remove":
		if a.Number < 1 || a.Number > len(v.Rules) || i != (state.Instruction{}) {
			return "", state.ErrInstructions
		}
		i = v.Rules[a.Number-1]
		label = "移除"
	case "add":
		if a.Number != 0 || !i.Valid() || r.Options.Redaction.ContainsSecret(i.Text) {
			return "", state.ErrInstructions
		}
		if slices.Contains(v.Rules, i) {
			return "這條常駐指令已生效。", nil
		}
		if len(v.Rules) >= 8 {
			return "", fmt.Errorf("eight standing instructions already active")
		}
	default:
		return "", state.ErrInstructions
	}
	preview := "<b>確認" + label + "常駐指令？</b>\n<pre>" + html.EscapeString(r.Options.Redaction.Redact(describeInstruction(i))) + "</pre>\n本私人聊天室所有話題，直到手動移除。限制僅涵蓋列出的內建工具，不會隔離網路或變更聊天模型。"
	if !remove && i.Mode == "offline_only" {
		g := r.Config.Speech
		if !g.Valid() || g.ChatID != m.ChatID || g.UserID != m.UserID || g.TopicID != m.TopicID || g.WhisperModel == "" || g.PiperModel == "" {
			preview += "\n本話題未完整設定本機語音。缺少對應模型的功能將無法使用。"
		}
	}
	if remove && i.Mode != "guidance" {
		preview += "\n移除後可能重新允許已設定的外部服務。"
	}
	err = r.sendApproval(ctx, m, approvalAction{preview: preview, confirm: "確認" + label, apply: func(ctx context.Context) (string, error) {
		if !r.allowed(m) || (!remove && r.Options.Redaction.ContainsSecret(i.Text)) {
			return "", state.ErrInstructions
		}
		if err := r.Store.ApplyInstruction(ctx, m, v.Revision, i, remove); err != nil {
			return "", err
		}
		return "已" + label + "常駐指令。使用 /rules 查看。", nil
	}})
	if err != nil {
		return "", err
	}
	t.proposed = true
	return "Pending Telegram confirmation. Do not claim the instruction changed yet.", nil
}

func (r *Runtime) instructionCommand(ctx context.Context, m platform.Message, fields []string) error {
	if m.ChatID <= 0 {
		return r.reply(m, "常駐指令僅限私人聊天室。")
	}
	a := instructionArgs{Action: "list"}
	if len(fields) == 3 && fields[1] == "remove" {
		a.Action = "remove"
		a.Number, _ = strconv.Atoi(fields[2])
	} else if len(fields) == 3 {
		a.Action = "add"
		a.Scope = fields[1]
		a.Mode = fields[2]
	} else if len(fields) != 1 {
		return r.reply(m, "使用 /rules、/rules speech offline_only 或 /rules remove 編號。")
	}
	t := memoryTools{interactive: true, scheduleTools: &scheduleTools{runtime: r, owner: m}}
	out, err := t.manageInstructions(ctx, a)
	if err != nil {
		return r.reply(m, "無法處理常駐指令，請用 /rules 核對設定。")
	}
	if t.proposed {
		return nil
	}
	return r.reply(m, out)
}
