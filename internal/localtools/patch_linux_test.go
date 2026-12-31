package localtools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"q-agent/internal/llm"
)

func workspaceCall(t *testing.T, dir, name, raw string) (string, error) {
	t.Helper()
	return Execute(t.Context(), llm.ToolCall{Name: name, Arguments: json.RawMessage(raw)}, Options{WorkingDir: dir})
}

func TestWorkspaceGlob(t *testing.T) {
	dir := t.TempDir()
	for _, file := range []string{"z.go", "a.go", "a/深/b.go", "a/c.txt", ".hidden/file.go", "a/.test.go"} {
		p := filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("a", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string]string{
		`{"pattern":"**/*.go"}`:                       `{"files":["a.go","a/深/b.go","z.go"],"truncated":false}`,
		`{"pattern":"**/**/[ab].go","limit":1}`:       `{"files":["a.go"],"truncated":true}`,
		`{"pattern":"**/*.go","include_hidden":true}`: `{"files":[".hidden/file.go","a.go","a/.test.go","a/深/b.go","z.go"],"truncated":false}`,
		`{"pattern":"*.txt"}`:                         `{"files":[],"truncated":false}`,
	} {
		got, err := workspaceCall(t, dir, "glob", input)
		if err != nil || got != want {
			t.Fatalf("%s %s %v", input, got, err)
		}
	}
	for _, raw := range []string{`{"pattern":"../*"}`, `{"pattern":"/tmp/*"}`, `{"pattern":"["}`, `{"pattern":"*","limit":101}`, `{"pattern":"*","path":"."}`} {
		if _, err := workspaceCall(t, dir, "glob", raw); err == nil {
			t.Fatal(raw)
		}
	}
}

func TestWorkspacePatch(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(text), 0700); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		t.Helper()
		v, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(v)
	}
	write(a, "前\r\n後")
	write(b, "aaa")
	const first = `{"path":"a","old_text":"前\r\n","new_text":"改\r\n"}`
	call := func(second string) (string, error) {
		return workspaceCall(t, dir, "apply_patch", `{"edits":[`+first+","+second+"]}")
	}
	if err := os.Symlink(b, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(dir, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(dir, "binary"), "aaa\x00")
	write(filepath.Join(dir, "invalid"), "aaa\xff")
	write(filepath.Join(dir, "locked"), "aaa")
	if err := os.Chmod(filepath.Join(dir, "locked"), 0400); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../b", b, "link", "sub/b", "pipe", "binary", "invalid", "locked", "missing"} {
		data, _ := json.Marshal(map[string]string{"path": path, "old_text": "aaa", "new_text": "changed"})
		if _, err := call(string(data)); err == nil || read(a) != "前\r\n後" || read(b) != "aaa" {
			t.Fatal(path)
		}
	}
	for _, bad := range []string{first, `{"path":"b","old_text":"aa","new_text":"b"}`, `{"path":"b","old_text":"aaa","new_text":null}`, `{"path":"b","old_text":"aaa","new_text":"x","force":true}`} {
		if _, err := call(bad); err == nil || read(a) != "前\r\n後" {
			t.Fatal(bad)
		}
	}
	if _, err := workspaceCall(t, dir, "apply_patch", `{"edits":[{"path":"a","old_text":"前\n","new_text":"X"}]}`); err == nil {
		t.Fatal("normalized CRLF")
	}
	const second = `{"path":"b","old_text":"aaa","new_text":""}`
	if err := os.Link(b, filepath.Join(dir, "hard")); err != nil {
		t.Fatal(err)
	}
	if out, err := call(second); err == nil || !strings.Contains(out, "not_written") || read(a) != "前\r\n後" {
		t.Fatal(out, err)
	}
	if err := os.Remove(filepath.Join(dir, "hard")); err != nil {
		t.Fatal(err)
	}
	if out, err := call(second); err != nil || strings.Count(out, "updated") != 2 || read(a) != "改\r\n後" || read(b) != "" {
		t.Fatal(out, err)
	}
	if st, err := os.Stat(a); err != nil || st.Mode().Perm() != 0700 {
		t.Fatal("permissions changed")
	}
}

// Inject a competing write at the first cancellation checkpoint after
// file one changes, without relying on scheduler timing.
type patchContext struct {
	context.Context
	check func() error
}

func (c patchContext) Err() error { return c.check() }

func TestWorkspacePatchRollback(t *testing.T) {
	for _, mode := range []string{"cancel", "conflict", "external"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
			write := func(path, text string) {
				if err := os.WriteFile(path, []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
			}
			read := func(path string) string {
				v, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return string(v)
			}
			write(a, "x")
			write(b, "x")
			ctx := patchContext{t.Context(), func() error {
				if read(a) == "new" {
					if mode == "cancel" {
						return context.Canceled
					}
					if mode == "external" {
						write(a, "other")
					}
					write(b, "other")
				}
				return nil
			}}
			raw := []byte(`{"edits":[{"path":"a","old_text":"x","new_text":"new"},{"path":"b","old_text":"x","new_text":"new"}]}`)
			out, err := applyPatch(ctx, dir, raw)
			if err == nil {
				t.Fatal(out)
			}
			if mode == "external" {
				if read(a) != "other" || !strings.Contains(out, "verify_manually") {
					t.Fatal(out)
				}
			} else if read(a) != "x" || !strings.Contains(out, "restored") {
				t.Fatal(out)
			}
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) || read(b) != "x" {
					t.Fatal(out)
				}
			} else if read(b) != "other" || !strings.Contains(out, "conflict") {
				t.Fatal(out)
			}
			expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			defer cancel()
			for _, name := range []string{"glob", "apply_patch"} {
				if _, err := Execute(expired, llm.ToolCall{Name: name, Arguments: raw}, Options{WorkingDir: dir}); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
			}
		})
	}
}
