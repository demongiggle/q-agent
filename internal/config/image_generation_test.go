package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestImageGenerationConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	const valid = `[telegram]
allowed_users=[12]
[image_generation]
provider="openai"
model="gpt-image-1-mini"
chat_id=12
user_id=12
`
	writeConfig(t, p, valid)
	c, err := Load(p)
	if err != nil || !c.ImageGeneration.Valid() {
		t.Fatal(err)
	}
	for old, next := range map[string]string{"openai": "chatgpt", "gpt-image-1-mini": "unknown", "user_id=12": "user_id=1"} {
		writeConfig(t, p, strings.Replace(valid, old, next, 1))
		if _, err := Load(p); err == nil {
			t.Fatal(next)
		}
	}
}
