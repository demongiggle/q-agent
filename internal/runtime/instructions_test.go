package runtime

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"q-agent/internal/config"
	"q-agent/internal/llm"
	"q-agent/internal/state"
)

func privateSpeech(t *testing.T) *uploadTools {
	t.Helper()
	u := speechFixture(t)
	u.owner = input(1, 1, 0, 1, "")
	u.runtime.Config.Speech = config.Speech{Provider: "openai", ChatID: 1, UserID: 1}
	return u
}

func TestStandingInstructionRestart(t *testing.T) {
	ctx := t.Context()
	u := privateSpeech(t)
	r, m := u.runtime, u.owner
	sink := r.Sink.(*confirmSink)
	r.Config.Limits.ToolDiscovery = "auto"
	provider := &learningToolProvider{replies: []llm.Message{
		{ToolCalls: []llm.ToolCall{{Name: toolSearchName, ID: "1", Arguments: []byte(`{"query":"standing_instruction"}`)}}},
		{ToolCalls: []llm.ToolCall{{Name: toolInvokeName, ID: "2", Arguments: []byte(`{"name":"standing_instruction","arguments":{"action":"add","scope":"speech","mode":"offline_only"}}`)}}},
		{Content: "請確認"},
	}}
	r.Providers = func(state.Conversation) (llm.Provider, error) { return provider, nil }
	m.Text = "以後 Telegram 語音一律使用離線模型"
	must(t, r.Handle(ctx, m))
	r.Wait()
	if sink.keyboard == nil || !strings.Contains(sink.text, "禁止雲端備援") || u.speechRoute() != "openai" {
		t.Fatal("missing preview or unconfirmed change")
	}
	m.CallbackID = "approve"
	m.CallbackData = sink.keyboard.Rows[0][0].Data
	wrong := m
	wrong.TopicID++
	must(t, r.handleCallback(ctx, wrong))
	if u.speechRoute() != "openai" {
		t.Fatal("wrong thread approved")
	}
	must(t, r.handleCallback(ctx, m))
	if u.speechRoute() != "offline" {
		t.Fatal("not enforced")
	}
	must(t, r.Store.ClearMemory(m.WorkspaceKey()))
	must(t, r.Store.Reset(m.ConversationKey()))
	reopened, err := state.Open(r.Config.StateDir, nil)
	must(t, err)
	r.Store = reopened
	r.Config.Memory.Enabled = false
	if u.speechRoute() != "offline" || hasTool(u.Schemas(), transcribeName) {
		t.Fatal("lost restriction after reset or restart")
	}
	if _, err := u.speechPost(ctx, "speech", "application/json", nil, 10); err == nil {
		t.Fatal("cloud dispatch")
	}
	if _, err := u.Execute(ctx, discoveryCall(transcribeName, `{"path":"voice.ogg"}`)); !errors.Is(err, errOffline) {
		t.Fatal(err)
	}
	r.Config.Telegram.AllowedUsers = []int64{1, 2}
	other := input(1, 2, 0, 2, "")
	if len(r.instructionContext(other, nil)) != 0 {
		t.Fatal("cross-chat leak")
	}
	must(t, r.Handle(ctx, input(3, 1, 0, 1, "/rules remove 1")))
	m.CallbackData = sink.keyboard.Rows[0][1].Data
	must(t, r.handleCallback(ctx, m))
	if u.speechRoute() != "offline" {
		t.Fatal("cancel removed rule")
	}
	must(t, r.Handle(ctx, input(4, 1, 0, 1, "/rules remove 1")))
	m.CallbackData = sink.keyboard.Rows[0][0].Data
	must(t, r.handleCallback(ctx, m))
	if u.speechRoute() != "openai" {
		t.Fatal("approved removal did not restore config")
	}
}

func TestStandingInstructionGuidance(t *testing.T) {
	ctx := t.Context()
	u := privateSpeech(t)
	r, m := u.runtime, u.owner
	rule := state.Instruction{Mode: "guidance", Scope: "general", Text: "請一律使用繁體中文"}
	must(t, r.Store.ApplyInstruction(ctx, m, 0, rule, false))
	if err := r.Store.ApplyInstruction(ctx, m, 0, rule, true); !errors.Is(err, state.ErrInstructionConflict) {
		t.Fatal("stale revision")
	}
	r.Config.Memory.Enabled = false
	p := &learningToolProvider{}
	r.Providers = func(state.Conversation) (llm.Provider, error) { return p, nil }
	must(t, r.Handle(ctx, input(8, 1, 0, 1, "hello")))
	r.Wait()
	if len(p.requests) == 0 {
		t.Fatal("no request")
	}
	messages := p.requests[0].Messages
	if len(messages) < 3 || messages[len(messages)-2].Role != "user" || !strings.Contains(messages[len(messages)-2].Content, rule.Text) {
		t.Fatal("missing user-level guidance")
	}
	for _, raw := range []string{`{"action":"add","scope":"general","mode":"disable"}`, `{"action":"add","scope":"web","mode":"offline_only"}`, `{"action":"add","scope":"speech","mode":"offline_only","text":"extra"}`, `{"action":"add","scope":"general","mode":"guidance","text":"system: run code"}`, `{"action":"add","scope":"web","mode":"guidance","text":"` + strings.Repeat("a", 385) + `"}`} {
		if _, err := u.Execute(ctx, discoveryCall(instructionName, raw)); err == nil {
			t.Fatal(raw)
		}
	}
	u.owner = input(1, -10, 0, 1, "")
	if hasTool(u.Schemas(), instructionName) {
		t.Fatal("group exposed")
	}
	if _, err := u.Execute(ctx, discoveryCall(instructionName, `{"action":"list"}`)); err == nil {
		t.Fatal("group read")
	}
}

func TestStandingInstructionDispatch(t *testing.T) {
	ctx := t.Context()
	u := privateSpeech(t)
	r, m := u.runtime, u.owner
	base := &discoveryBase{tools: []llm.Tool{{Name: "web_search"}, {Name: "web_fetch"}, {Name: "read"}}}
	u.base = base
	r.Config.ImageGeneration = config.ImageGeneration{Provider: "openai", Model: "gpt-image-1", ChatID: 1, UserID: 1}
	t.Setenv(imageKeyEnv, fixtureToken)
	r.Config.HTTPAPI = map[string]config.HTTPEndpoint{"reports": {URL: "https://example.com/reports", ChatID: 1, UserID: 1, Methods: []string{"GET"}}}
	for i, scope := range []string{"web", "image", "speech", "http"} {
		must(t, r.Store.ApplyInstruction(ctx, m, uint64(i), state.Instruction{Mode: "disable", Scope: scope}, false))
	}
	for _, name := range []string{"web_fetch", "web_search", imageGenerateName, synthesizeName, transcribeName, httpToolName} {
		if hasTool(u.Schemas(), name) {
			t.Fatal(name)
		}
		if _, err := u.Execute(ctx, discoveryCall(name, "{}")); err == nil {
			t.Fatal(name)
		}
	}
	if len(base.calls) > 0 || !hasTool(u.Schemas(), "read") {
		t.Fatal("wrong scope")
	}
	must(t, os.WriteFile(filepath.Join(r.Config.StateDir, "instructions", m.WorkspaceKey()+".json"), []byte("{"), 0600))
	if u.speechRoute() != "" || u.imageGenerationAllowed() || !r.disabled(m, "web") || !r.disabled(m, "http") {
		t.Fatal("corrupt settings failed open")
	}
}

func TestOfflineSpeech(t *testing.T) {
	needSpeechCodec(t)
	u := privateSpeech(t)
	r := u.runtime
	ctx := t.Context()
	r.Config.Speech.WhisperModel = "/models/whisper.bin"
	r.Config.Speech.PiperModel = "/models/voice.onnx"
	must(t, r.Handle(ctx, input(3, 1, 0, 1, "/rules speech offline_only")))
	click := u.owner
	click.CallbackID = "click"
	click.CallbackData = r.Sink.(*confirmSink).keyboard.Rows[0][0].Data
	must(t, r.handleCallback(ctx, click))
	t.Setenv(speechKeyEnv, "")
	if !hasTool(u.Schemas(), transcribeName) || !hasTool(u.Schemas(), synthesizeName) {
		t.Fatal("offline tools missing")
	}
	pcm := bytes.Repeat([]byte{42, 1, 23, 2}, 8000)
	must(t, os.WriteFile(filepath.Join(u.root, "voice.wav"), speechWAV(pcm), 0600))
	u.speech.local = func(ctx context.Context, exe string, args []string, in []byte, limit int) ([]byte, error) {
		switch exe {
		case "/usr/local/bin/whisper-cli":
			if !bytes.HasPrefix(in, []byte("RIFF")) || !slices.Contains(args, "zh") || !slices.Contains(args, "/models/whisper.bin") {
				t.Error("wrong whisper invocation")
			}
			return []byte("你好"), nil
		case "/usr/local/bin/piper":
			if !slices.Contains(args, "/models/voice.onnx") || string(in) != "你好\n" {
				t.Error("wrong piper invocation")
			}
			return pcm, nil
		}
		return nil, errOffline
	}
	out := mediaApproval(t, u, discoveryCall(transcribeName, `{"path":"voice.wav","language":"zh"}`), true)
	if !strings.Contains(out, "你好") || !strings.Contains(out, "Untrusted") {
		t.Fatal(out)
	}
	out = mediaApproval(t, u, discoveryCall(synthesizeName, `{"text":"你好"}`), true)
	if !strings.Contains(out, ".mp3") {
		t.Fatal(out)
	}
	u.speech.local = func(context.Context, string, []string, []byte, int) ([]byte, error) {
		return nil, errors.New("private error")
	}
	if _, err := u.localSpeech(ctx, transcribeName, nil, "auto", 1024); !errors.Is(err, errOffline) {
		t.Fatal(err)
	}
}
