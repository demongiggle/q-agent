package config

import (
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestConfigLoadCheckMigrateAndEditLifecycle(t *testing.T) {
	const original = `# Preserve this comment.
state_dir = './state'
[telegram]
token_env = 'Q_AGENT_TEST_CONFIG_TOKEN'
approved_user_ids = [5]
approved_chat_ids = [5, 7, -10]
[provider]
name = 'ollama'
model = 'initial'
[memory]
model = 'old-digest-model'
`
	path := editFile(t, original)
	dir := filepath.Dir(path)
	t.Setenv("Q_AGENT_TEST_CONFIG_TOKEN", "synthetic-telegram-test-token")

	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(loaded.Telegram.AllowedUsers, []int64{5, 7}) ||
		!slices.Equal(loaded.Telegram.AllowedGroups, []int64{-10}) ||
		loaded.Memory.Model != "" || loaded.Memory.Override.Model != "old-digest-model" {
		t.Fatalf("in-memory migration: %+v %+v", loaded.Telegram, loaded.Memory)
	}
	report := Check(path)
	warnings := strings.Join(report.Warnings, "\n")
	if !report.Valid || len(report.Errors) != 0 ||
		!strings.Contains(warnings, "telegram.approved_user_ids") ||
		!strings.Contains(warnings, "telegram.approved_chat_ids") {
		t.Fatalf("read-only check of legacy keys: %+v", report)
	}
	if string(readEdit(t, path)) != original || len(backups(t, dir)) != 0 {
		t.Fatal("Load or Check rewrote the document or created a backup")
	}

	migrated, migration, err := LoadMigrated(path)
	if err != nil || !migration.Migrated || migration.Backup == "" ||
		len(migration.Changes) != 2 || !reflect.DeepEqual(migrated, loaded) {
		t.Fatalf("LoadMigrated report=%+v err=%v, config equals Load=%v", migration, err, reflect.DeepEqual(migrated, loaded))
	}
	if got := string(readEdit(t, migration.Backup)); got != original {
		t.Fatal("migration backup differs from the original bytes")
	}
	beforeEdit := string(readEdit(t, path))
	if strings.Contains(beforeEdit, "approved_") || !strings.Contains(beforeEdit, "# Preserve this comment.") ||
		!strings.Contains(beforeEdit, "model = 'old-digest-model'") {
		t.Fatalf("migration persisted unexpected settings:\n%s", beforeEdit)
	}

	err = Update(path, map[string]any{"provider.model": "replacement", "limits.max_concurrent": 3})
	if err == nil || err.Error() != "updated configuration is invalid; no changes saved" {
		t.Fatalf("rejected update diagnostic: %v", err)
	}
	if string(readEdit(t, path)) != beforeEdit {
		t.Fatal("rejected batch changed the file")
	}

	if err := Update(path, map[string]any{"provider.model": "replacement", "sandbox.worker": "./bin/custom"}); err != nil {
		t.Fatal(err)
	}
	saved := string(readEdit(t, path))
	reopened, again, err := LoadMigrated(path)
	if err != nil || again.Migrated || again.Backup != "" ||
		reopened.Provider.Model != "replacement" || reopened.Sandbox.Worker != filepath.Join(dir, "bin", "custom") ||
		reopened.Memory.Override.Model != "old-digest-model" || !reflect.DeepEqual(reopened.Telegram, loaded.Telegram) {
		t.Fatalf("reopen after edit: %+v, migration=%+v, err=%v", reopened, again, err)
	}
	if string(readEdit(t, path)) != saved || !slices.Equal(backups(t, dir), []string{migration.Backup}) ||
		string(readEdit(t, migration.Backup)) != original {
		t.Fatal("reopen rewrote the file or changed its migration backup")
	}
}

func TestConfigCheckSandboxReadinessIsConditional(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	t.Setenv("Q_AGENT_TEST_CONFIG_TOKEN", "synthetic-telegram-test-token")
	body := `[telegram]
token_env = 'Q_AGENT_TEST_CONFIG_TOKEN'
allowed_users = [1]
[sandbox]
enabled = false
base_image = 'missing.tar'
bubblewrap = ` + strconv.Quote(filepath.Join(dir, "missing-bwrap")) + "\n"
	writeConfig(t, path, body)
	if report := Check(path); !report.Valid || len(report.Errors) != 0 {
		t.Fatalf("disabled sandbox readiness: %+v", report)
	}
	body = strings.Replace(body, "enabled = false", "enabled = true", 1)
	writeConfig(t, path, body)
	report := Check(path)
	if report.Valid || len(report.Errors) != 2 ||
		!strings.HasPrefix(report.Errors[0], "sandbox.base_image: completed base image required; run q-agent image build:") ||
		!strings.HasPrefix(report.Errors[1], "sandbox: ") {
		t.Fatalf("enabled sandbox readiness: %+v", report)
	}
	if string(readEdit(t, path)) != body {
		t.Fatal("readiness check changed configuration")
	}
}
