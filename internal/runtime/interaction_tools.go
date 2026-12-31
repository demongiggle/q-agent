package runtime

import (
	"context"
	"errors"
	"html"
	"slices"
	"strings"
	"time"
	"unicode"

	"q-agent/internal/llm"
)

var interactionNames = []string{"send_message", "ask_user", "send_buttons", "react_message"}
var reactions = []string{"👍", "❤", "🔥", "👏", "🎉", "🤔", "🙏", "👌", "👀"}

type interactionState struct {
	progress     []string
	lastProgress time.Time
	asked        int
	reacted      bool
}

func (t *uploadTools) interactionEnabled() bool {
	_, ok := t.runtime.Sink.(questionSink)
	return ok && t.interactive && t.owner.MessageID > 0 && t.owner.UserID > 0 && t.runtime.allowed(t.owner)
}

func (t *uploadTools) interactionSchemas() []llm.Tool {
	if !t.interactionEnabled() {
		return nil
	}
	text := map[string]any{"type": "string", "description": "Plain text, up to 800 UTF-8 bytes. Never include secrets."}
	return []llm.Tool{
		{Name: "send_message", Description: "Queue a brief progress update here. At most three per task, 30 seconds apart. Still give a final answer.", Parameters: object(map[string]any{"text": text}, "text")},
		{Name: "ask_user", Description: "Ask the requester for missing information and wait up to five minutes for a direct text reply. Never request secrets or approval. Stop if expired.", Parameters: object(map[string]any{"text": text}, "text")},
		{Name: "send_buttons", Description: "Ask the requester to choose one option and wait up to five minutes. This is not authorization. Stop if expired.", Parameters: object(map[string]any{"text": text, "choices": map[string]any{"type": "array", "minItems": 2, "maxItems": 5, "items": map[string]any{"type": "string", "description": "Unique label up to 64 UTF-8 bytes"}}}, "text", "choices")},
		{Name: "react_message", Description: "React once to the initiating Telegram message only.", Parameters: object(map[string]any{"emoji": map[string]any{"type": "string", "enum": reactions}}, "emoji")},
	}
}

func (t *uploadTools) safeInteraction(text string, max int) bool {
	return len(text) <= max && strings.TrimSpace(text) != "" && !t.runtime.Options.Redaction.ContainsSecret(text) && strings.IndexFunc(text, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) < 0
}

func (t *uploadTools) interact(ctx context.Context, call llm.ToolCall) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !t.interactionEnabled() || len(call.Arguments) > 4096 {
		return "", errors.New("interaction unavailable")
	}
	sink := t.runtime.Sink.(questionSink)
	invalid := errors.New("invalid or sensitive interaction arguments")
	switch call.Name {
	case "react_message":
		var a struct {
			Emoji string `json:"emoji"`
		}
		if decodeArguments(call.Arguments, &a) != nil || !slices.Contains(reactions, a.Emoji) {
			return "", invalid
		}
		if t.reacted {
			return `{"status":"limited"}`, nil
		}
		t.reacted = true
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := sink.React(ctx, t.owner, a.Emoji); err != nil {
			return "", errors.New("reaction unavailable; do not retry")
		}
		return `{"status":"reacted"}`, nil
	case "send_message":
		var a struct {
			Text string `json:"text"`
		}
		if decodeArguments(call.Arguments, &a) != nil || !t.safeInteraction(a.Text, 800) {
			return "", invalid
		}
		key := strings.Join(strings.Fields(a.Text), " ")
		if slices.Contains(t.progress, key) {
			return `{"status":"duplicate"}`, nil
		}
		if len(t.progress) >= 3 || time.Since(t.lastProgress) < 30*time.Second {
			return `{"status":"limited"}`, nil
		}
		t.progress = append(t.progress, key)
		t.lastProgress = time.Now()
		if err := t.runtime.Store.QueueTaskNotice(t.owner, "progress", len(t.progress), []string{html.EscapeString(key)}); err != nil {
			return "", errors.New("could not queue progress")
		}
		return `{"status":"queued"}`, nil
	}
	var a struct {
		Text    string   `json:"text"`
		Choices []string `json:"choices"`
	}
	if decodeArguments(call.Arguments, &a) != nil || !t.safeInteraction(a.Text, 800) {
		return "", invalid
	}
	if call.Name == "send_buttons" {
		if len(a.Choices) < 2 || len(a.Choices) > 5 {
			return "", invalid
		}
		for i, v := range a.Choices {
			v = strings.TrimSpace(v)
			if !t.safeInteraction(v, 64) || slices.Contains(a.Choices[:i], v) {
				return "", invalid
			}
			a.Choices[i] = v
		}
	} else if a.Choices != nil {
		return "", invalid
	}
	if t.asked >= 3 {
		return `{"status":"limited"}`, nil
	}
	t.asked++
	return t.runtime.ask(ctx, sink, t.owner, a.Text, a.Choices, 5*time.Minute)
}
