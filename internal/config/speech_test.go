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
