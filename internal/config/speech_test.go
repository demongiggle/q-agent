package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSpeechGrant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	const valid = `[telegram]
allowed_users=[12]
[speech]
provider="openai"
chat_id=12
user_id=12
topic_id=0
`
	writeConfig(t, path, valid)
	cfg, err := Load(path)
	if err != nil || !cfg.Speech.Valid() {
		t.Fatal(err)
	}
	for old, next := range map[string]string{"openai": "chatgpt", "user_id=12": "user_id=13", "topic_id=0": "topic_id=-1", "chat_id=12": "chat_id=0"} {
		writeConfig(t, path, strings.Replace(valid, old, next, 1))
		if _, err := Load(path); err == nil {
			t.Fatal(next)
		}
	}
}

func TestOfflineSpeechConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	const base = `[telegram]
allowed_users=[12]
[speech]
provider="offline"
chat_id=12
user_id=12
`
	for _, extra := range []string{"", `whisper_model="relative"`, `piper_model="/model"
piper_sample_rate=0x7fffffff`} {
		writeConfig(t, p, base+extra)
		if _, err := Load(p); err == nil {
			t.Fatal(extra)
		}
	}
	writeConfig(t, p, base+`whisper_model="/opt/whisper/model.bin"`)
	if _, err := Load(p); err != nil {
		t.Fatal(err)
	}
}
