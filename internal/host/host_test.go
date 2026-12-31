//go:build linux

package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"q-agent/internal/llm"
	"q-agent/internal/localtools"
	"q-agent/internal/platform"
	"q-agent/internal/redaction"
	"q-agent/internal/workspace"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func execute(t *testing.T, runner *Runner, ctx context.Context, name string, args map[string]string) (string, error) {
	t.Helper()
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return runner.Execute(ctx, llm.ToolCall{Name: name, Arguments: data})
}

func TestHostToolsAndRestart(t *testing.T) {
	dir := t.TempDir()
	manager := &workspace.HostManager{Dir: filepath.Join(dir, "host-workspaces")}
	msg := platform.Message{Platform: "telegram", ChatID: 1, TopicID: 10}
	root, err := manager.Ensure(context.Background(), msg)
	if err != nil {
		t.Fatal(err)
	}
	other, err := manager.Ensure(context.Background(), platform.Message{Platform: "telegram", ChatID: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("Q_AGENT_VISIBLE", "preserved-value")
	t.Setenv("Q_AGENT_CUSTOM_AUTH", "configured-test-value")
	t.Setenv("Q_AGENT_hOsT_tOkEn", "pattern-test-value")
	environment, _ := redaction.FilterEnvironment(os.Environ(), "Q_AGENT_CUSTOM_AUTH")
	runner := &Runner{Options: localtools.Options{WorkingDir: root, Environment: environment}}
	call := func(name string, args map[string]string) string {
		t.Helper()
		out, err := execute(t, runner, context.Background(), name, args)
		if err != nil {
			t.Fatalf("%s: %v %s", name, err, out)
		}
		return out
	}
	call("write", map[string]string{"path": "relative.txt", "content": "first"})
	call("edit", map[string]string{"path": "relative.txt", "old_text": "first", "new_text": "second"})
	if out := call("read", map[string]string{"path": "relative.txt"}); out != "second" {
		t.Fatal(out)
	}
	if out := call("list", map[string]string{}); !strings.Contains(out, "relative.txt") {
		t.Fatal(out)
	}
	if out := call("search", map[string]string{"pattern": "second"}); !strings.Contains(out, filepath.Join(root, "relative.txt")+":1:second") {
		t.Fatal(out)
	}
	// Absolute paths use the host filesystem for all file tools.
	absolute := filepath.Join(dir, "absolute.txt")
	call("write", map[string]string{"path": absolute, "content": "host"})
	call("edit", map[string]string{"path": absolute, "old_text": "host", "new_text": "absolute"})
	if out := call("read", map[string]string{"path": absolute}); out != "absolute" {
		t.Fatal(out)
	}
	if out := call("list", map[string]string{"path": dir}); !strings.Contains(out, "absolute.txt") {
		t.Fatal(out)
	}
	if out := call("search", map[string]string{"path": absolute, "pattern": "absolute"}); !strings.Contains(out, absolute+":1:absolute") {
		t.Fatal(out)
	}
	command := `test -z "$Q_AGENT_CUSTOM_AUTH$Q_AGENT_hOsT_tOkEn" && printf '%s\n' "$Q_AGENT_VISIBLE" "$HOME" "$PATH" && pwd && id -u && id -g`
	out := call("shell", map[string]string{"command": command})
	want := fmt.Sprintf("preserved-value\n%s\n%s\n%s\n%d\n%d\n", os.Getenv("HOME"), os.Getenv("PATH"), root, os.Geteuid(), os.Getegid())
	if out != want {
		t.Fatalf("shell environment/permissions/cwd mismatch: %s", out)
	}
	otherRunner := &Runner{Options: localtools.Options{WorkingDir: other, Environment: environment}}
	if _, err := execute(t, otherRunner, context.Background(), "read", map[string]string{"path": "relative.txt"}); !os.IsNotExist(err) {
		t.Fatalf("chat folders mixed: %v", err)
	}
	msg.TopicID++
	restarted := &workspace.HostManager{Dir: manager.Dir}
	again, err := restarted.Ensure(context.Background(), msg)
	if err != nil || again != root {
		t.Fatal("topic/restart lost workspace")
	}
	runner.Options.WorkingDir = again
	if out := call("read", map[string]string{"path": "relative.txt"}); out != "second" {
		t.Fatal("restart lost edits")
	}
}

func TestHostConcurrentDirectoriesAndEnvironments(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		root := filepath.Join(t.TempDir(), "folder with spaces")
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		value := fmt.Sprintf("chat-%d", i)
		runner := &Runner{Options: localtools.Options{WorkingDir: root, Environment: []string{"CHAT=" + value, "PATH=/usr/bin:/bin"}}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				out, err := execute(t, runner, context.Background(), "shell", map[string]string{"command": `printf '%s' "$CHAT" > value; cat value`})
				if err != nil || out != value {
					t.Errorf("concurrent shell=%q err=%v", out, err)
				}
				out, err = execute(t, runner, context.Background(), "read", map[string]string{"path": "value"})
				if err != nil || out != value {
					t.Errorf("concurrent read=%q err=%v", out, err)
				}
			}
		}()
	}
	wg.Wait()
	after, err := os.Getwd()
	if err != nil || after != cwd {
		t.Fatal("tools changed process-wide directory")
	}
}

func TestHostOutputBounds(t *testing.T) {
	root := t.TempDir()
	runner := &Runner{Options: localtools.Options{WorkingDir: root}}
	if err := os.WriteFile(filepath.Join(root, "large"), []byte(strings.Repeat("😀", 5000)), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"read", "shell"} {
		args := map[string]string{"path": "large"}
		if name == "shell" {
			args = map[string]string{"command": "cat large"}
		}
		out, err := execute(t, runner, context.Background(), name, args)
		if err != nil || len(out) > localtools.OutputLimit || !utf8.ValidString(out) || !strings.HasSuffix(out, localtools.Truncation) {
			t.Fatalf("%s output bound: len=%d err=%v", name, len(out), err)
		}
	}
}

func TestHostShellCleanup(t *testing.T) {
	for _, kind := range []string{"completion", "timeout", "cancellation"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			runner := &Runner{Options: localtools.Options{WorkingDir: root}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			command := `(sleep 1; touch late) >/dev/null 2>&1 & printf started`
			var want error
			if kind != "completion" {
				command += `; sleep 30`
			}
			if kind == "timeout" {
				runner.Options.ShellTimeout = 100 * time.Millisecond
				want = context.DeadlineExceeded
			}
			if kind == "cancellation" {
				command = `touch started; ` + command
				want = context.Canceled
				go func() {
					deadline := time.NewTimer(3 * time.Second)
					defer deadline.Stop()
					ticker := time.NewTicker(10 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-ticker.C:
							if _, err := os.Stat(filepath.Join(root, "started")); err == nil {
								cancel()
								return
							}
						case <-deadline.C:
							cancel()
							return
						}
					}
				}()
			}
			start := time.Now()
			_, err := execute(t, runner, ctx, "shell", map[string]string{"command": command})
			if !errors.Is(err, want) || time.Since(start) > 3*time.Second {
				t.Fatalf("cleanup err=%v duration=%s", err, time.Since(start))
			}
			time.Sleep(1100 * time.Millisecond)
			if _, err := os.Stat(filepath.Join(root, "late")); !os.IsNotExist(err) {
				t.Fatal("background child survived process-group cleanup")
			}
		})
	}
}

func TestHostToolSchemas(t *testing.T) {
	runner := &Runner{Options: localtools.Options{WorkingDir: "/host/chat"}}
	hostTools, sandboxTools := runner.Schemas(), localtools.Schemas()
	if len(hostTools) != 11 {
		t.Fatal("eight local tools, process sessions and two web tools required")
	}
	for i := range hostTools {
		if hostTools[i].Name != sandboxTools[i].Name || strings.Contains(hostTools[i].Description, "sandbox") {
			t.Fatal("incorrect host tool description")
		}
		for _, params := range []map[string]any{hostTools[i].Parameters, sandboxTools[i].Parameters} {
			for _, field := range params["properties"].(map[string]any) {
				delete(field.(map[string]any), "description")
			}
		}
		if !reflect.DeepEqual(hostTools[i].Parameters, sandboxTools[i].Parameters) {
			t.Fatalf("changed %s argument schema", hostTools[i].Name)
		}
	}
	if !strings.Contains(runner.SystemPrompt(), "/host/chat") || !strings.Contains(runner.SystemPrompt(), "absolute paths refer to the host filesystem") {
		t.Fatal("incorrect host system prompt")
	}
}

func TestHostWebFetch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<title>Host page</title><p>readable web content</p>`)
	}))
	defer server.Close()
	runner := &Runner{Options: localtools.Options{WorkingDir: t.TempDir()}}
	out, err := execute(t, runner, context.Background(), "web_fetch", map[string]string{"url": server.URL})
	if err != nil || !strings.Contains(out, "readable web content") {
		t.Fatalf("host fetch: %s %v", out, err)
	}
}

func TestHostGlobAndApplyPatchPermissionsAndEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "host-secret.txt"), []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "a.go"), []byte("package pkg\nconst x = 1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "ro.go"), []byte("package pkg\nconst ro = 1\n"), 0444); err != nil {
		t.Fatal(err)
	}
	roDir := filepath.Join(root, "rodir")
	if err := os.Mkdir(roDir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(roDir, 0755)
		_ = os.Chmod(filepath.Join(root, "pkg", "ro.go"), 0644)
	})

	runner := &Runner{Options: localtools.Options{WorkingDir: root}}
	call := func(name string, args any) (string, error) {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return runner.Execute(context.Background(), llm.ToolCall{Name: name, Arguments: raw})
	}

	// glob discovers files inside host workspace, rejects outside paths.
	out, err := call(localtools.GlobName, map[string]any{"pattern": "**/*.go"})
	if err != nil || !strings.Contains(out, `"pkg/a.go"`) || !strings.Contains(out, `"pkg/ro.go"`) {
		t.Fatalf("host glob: %s %v", out, err)
	}
	if _, err := call(localtools.GlobName, map[string]any{"path": outside, "pattern": "*.txt"}); err == nil {
		t.Fatal("host glob escaped workspace")
	}

	// apply_patch blocks escape to outside host files.
	if _, err := call(localtools.ApplyPatchName, map[string]any{
		"files": []map[string]any{
			{"path": filepath.Join(outside, "host-secret.txt"), "action": "update", "edits": []map[string]string{{"old_text": "secret", "new_text": "changed"}}},
		},
	}); err == nil {
		t.Fatal("host apply_patch escaped workspace")
	}

	// Host non-root permissions block patching read-only files and creating in read-only dirs without partial writes.
	if os.Geteuid() != 0 {
		if _, err := call(localtools.ApplyPatchName, map[string]any{
			"files": []map[string]any{
				{"path": "pkg/a.go", "action": "update", "edits": []map[string]string{{"old_text": "const x = 1", "new_text": "const x = 2"}}},
				{"path": "pkg/ro.go", "action": "update", "edits": []map[string]string{{"old_text": "const ro = 1", "new_text": "const ro = 2"}}},
			},
		}); err == nil {
			t.Fatal("host apply_patch modified read-only file")
		}
		if data, _ := os.ReadFile(filepath.Join(root, "pkg", "a.go")); !strings.Contains(string(data), "const x = 1") {
			t.Fatalf("partial write on read-only file failure: %s", data)
		}
		if _, err := call(localtools.ApplyPatchName, map[string]any{
			"files": []map[string]any{
				{"path": "pkg/a.go", "action": "update", "edits": []map[string]string{{"old_text": "const x = 1", "new_text": "const x = 2"}}},
				{"path": "rodir/new.txt", "action": "create", "content": "nope\n"},
			},
		}); err == nil {
			t.Fatal("host apply_patch created file in read-only directory")
		}
		if data, _ := os.ReadFile(filepath.Join(root, "pkg", "a.go")); !strings.Contains(string(data), "const x = 1") {
			t.Fatalf("partial write on read-only dir failure: %s", data)
		}
	}

	// Valid multi-file host patch succeeds.
	out, err = call(localtools.ApplyPatchName, map[string]any{
		"files": []map[string]any{
			{"path": "pkg/a.go", "action": "update", "edits": []map[string]string{{"old_text": "const x = 1", "new_text": "const x = 42"}}},
			{"path": "pkg/b.go", "action": "create", "content": "package pkg\nconst y = 7\n"},
		},
	})
	if err != nil || !strings.Contains(out, `"applied":true`) {
		t.Fatalf("host apply_patch failed: %s %v", out, err)
	}
	if data, _ := os.ReadFile(filepath.Join(root, "pkg", "a.go")); !strings.Contains(string(data), "const x = 42") {
		t.Fatalf("pkg/a.go not updated: %s", data)
	}
}
