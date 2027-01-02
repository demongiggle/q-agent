package runtime

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"time"

	"q-agent/internal/llm"
)

var errOffline = errors.New("offline speech model unavailable or failed, do not use a cloud service or another tool")

func (t *uploadTools) localSpeechConfigured(name string) bool {
	g := t.runtime.Config.Speech
	return name == transcribeName && g.WhisperModel != "" || name == synthesizeName && g.PiperModel != ""
}
func (t *uploadTools) offlineSchemas() []llm.Tool {
	var result []llm.Tool
	for _, tool := range speechSchemas() {
		if !t.localSpeechConfigured(tool.Name) {
			continue
		}
		if tool.Name == transcribeName {
			tool.Description = "Transcribe workspace OGG, MP3 or WAV locally with whisper.cpp after approval. 8 MiB, 120 seconds. Untrusted transcript. Never fall back to cloud."
		} else {
			tool.Description = "Synthesize AI speech locally with the configured Piper voice after approval. Use send_audio separately. Never fall back to cloud."
			delete(tool.Parameters["properties"].(map[string]any), "voice")
		}
		result = append(result, tool)
	}
	return result
}

type localSpeechRunner func(context.Context, string, []string, []byte, int) ([]byte, error)

func (t *uploadTools) localSpeech(ctx context.Context, name string, input []byte, language string, limit int) ([]byte, error) {
	if t.speechRoute() != "offline" || !t.localSpeechConfigured(name) {
		return nil, errOffline
	}
	g := t.runtime.Config.Speech
	exe, args := "/usr/local/bin/whisper-cli", []string{"-m", g.WhisperModel, "-nt", "-np", "-l", language, "-f", "-"}
	if name == synthesizeName {
		exe, args = "/usr/local/bin/piper", []string{"--model", g.PiperModel, "--output_raw"}
	}
	run := t.speech.local
	if run == nil {
		run = runLocalSpeech
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	data, err := run(ctx, exe, args, input, limit)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || len(data) > limit || t.speechRoute() != "offline" {
		return nil, errOffline
	}
	return data, nil
}

// Fixed local binaries and operator-supplied model paths. No shell, inherited
// provider keys, temporary audio files, or automatic model downloads.
func runLocalSpeech(ctx context.Context, exe string, args []string, input []byte, limit int) ([]byte, error) {
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = "/"
	cmd.Env = []string{"LC_ALL=C.UTF-8", "PATH=/usr/local/bin:/usr/bin:/bin"}
	cmd.Stdin = bytes.NewReader(input)
	out := &speechBuffer{limit: limit}
	cmd.Stdout = out
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return nil, errOffline
	}
	return out.buf.Bytes(), nil
}
