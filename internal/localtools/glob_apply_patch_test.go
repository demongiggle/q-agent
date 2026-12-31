package localtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"q-agent/internal/llm"
)

func execTool(t *testing.T, dir, name string, args any) (string, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return Execute(context.Background(), llm.ToolCall{Name: name, Arguments: raw}, Options{WorkingDir: dir})
}

func writeTestFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

func TestGlobRecursiveOrderingCapsHiddenAndSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "secret.go"), []byte("package secret\n"), 0644)

	for _, rel := range []string{
		"z.go",
		"a.go",
		"pkg/b.go",
		"pkg/sub/c.go",
		"pkg/sub/note.md",
		".hidden.go",
		".git/config.go",
		".github/workflows/ci.yml",
		"pkg/.env.local",
		"docs/a.md",
		"docs/nested/b.md",
	} {
		writeTestFile(t, filepath.Join(root, rel), []byte("ok\n"), 0644)
	}
	// Symlinks: file link, dir link, loop link, and outside-escape link.
	if err := os.Symlink(filepath.Join(root, "a.go"), filepath.Join(root, "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "pkg"), filepath.Join(root, "pkg_link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".", filepath.Join(root, "loop")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.go"), filepath.Join(root, "escape.go")); err != nil {
		t.Fatal(err)
	}

	runGlob := func(args map[string]any) globResult {
		t.Helper()
		out, err := execTool(t, root, GlobName, args)
		if err != nil {
			t.Fatalf("glob %v failed: %v", args, err)
		}
		var res globResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("invalid glob JSON %q: %v", out, err)
		}
		return res
	}

	// Recursive ** matches root and nested regular files in lexical order,
	// excluding hidden files/dirs and symlinks.
	got := runGlob(map[string]any{"pattern": "**/*.go"})
	want := []string{"a.go", "pkg/b.go", "pkg/sub/c.go", "z.go"}
	if !reflect.DeepEqual(got.Matches, want) || got.Count != 4 || got.Truncated || got.Base != "." {
		t.Fatalf("recursive **: got %+v want %v", got, want)
	}

	// include_hidden includes dotfiles/hidden dirs while still excluding symlinks.
	got = runGlob(map[string]any{"pattern": "**/*.go", "include_hidden": true})
	wantHidden := []string{".git/config.go", ".hidden.go", "a.go", "pkg/b.go", "pkg/sub/c.go", "z.go"}
	if !reflect.DeepEqual(got.Matches, wantHidden) || got.Count != len(wantHidden) {
		t.Fatalf("include_hidden: got %+v want %v", got, wantHidden)
	}

	// Explicit dot segment matches hidden directory/file without include_hidden.
	got = runGlob(map[string]any{"pattern": ".github/**/*.yml"})
	if !reflect.DeepEqual(got.Matches, []string{".github/workflows/ci.yml"}) {
		t.Fatalf("explicit hidden dir: got %+v", got)
	}
	got = runGlob(map[string]any{"pattern": "**/.env*"})
	if !reflect.DeepEqual(got.Matches, []string{"pkg/.env.local"}) {
		t.Fatalf("explicit hidden file: got %+v", got)
	}

	// Non-recursive pattern & character class.
	got = runGlob(map[string]any{"pattern": "[a-z].go"})
	if !reflect.DeepEqual(got.Matches, []string{"a.go", "z.go"}) {
		t.Fatalf("single-level class: got %+v", got)
	}

	// Trailing ** under a prefix.
	got = runGlob(map[string]any{"pattern": "docs/**"})
	if !reflect.DeepEqual(got.Matches, []string{"docs/a.md", "docs/nested/b.md"}) {
		t.Fatalf("docs/**: got %+v", got)
	}

	// Subdirectory base (relative and absolute inside workspace).
	for _, basePath := range []string{"pkg", filepath.Join(root, "pkg")} {
		got = runGlob(map[string]any{"path": basePath, "pattern": "**/*.go"})
		if !reflect.DeepEqual(got.Matches, []string{"pkg/b.go", "pkg/sub/c.go"}) || got.Base != "pkg" {
			t.Fatalf("subpath %s: got %+v", basePath, got)
		}
	}

	// Result cap produces deterministic first N matches with truncated=true.
	got = runGlob(map[string]any{"pattern": "**/*.go", "max_results": 2})
	if !reflect.DeepEqual(got.Matches, []string{"a.go", "pkg/b.go"}) || got.Count != 2 || !got.Truncated {
		t.Fatalf("max_results cap: got %+v", got)
	}

	// Output size bound keeps returned JSON valid within OutputLimit.
	longDir := t.TempDir()
	for i := 0; i < 200; i++ {
		name := fmt.Sprintf("dir_%03d/%s_%03d.txt", i, strings.Repeat("longname", 8), i)
		writeTestFile(t, filepath.Join(longDir, name), []byte("x"), 0644)
	}
	out, err := execTool(t, longDir, GlobName, map[string]any{"pattern": "**/*.txt", "max_results": 500})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > OutputLimit {
		t.Fatalf("glob output exceeded OutputLimit: %d", len(out))
	}
	var bounded globResult
	if err := json.Unmarshal([]byte(out), &bounded); err != nil {
		t.Fatalf("bounded glob output not valid JSON: %v", err)
	}
	if !bounded.Truncated || bounded.Count != len(bounded.Matches) || bounded.Count == 0 {
		t.Fatalf("unexpected bounded glob metadata: %+v", bounded)
	}
}

func TestGlobPathEscapeAndValidation(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(root, "file.txt"), []byte("hi"), 0644)
	writeTestFile(t, filepath.Join(outside, "secret.txt"), []byte("secret"), 0644)
	if err := os.Symlink(outside, filepath.Join(root, "escape_link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "sub"), filepath.Join(root, "inside_link")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0755); err != nil {
		t.Fatal(err)
	}

	bad := []string{
		`{"pattern":"**/*.txt","path":"../"}`,
		`{"pattern":"**/*.txt","path":"sub/../../"}`,
		`{"pattern":"**/*.txt","path":"sub/../sub"}`,
		fmt.Sprintf(`{"pattern":"**/*.txt","path":%q}`, outside),
		`{"pattern":"**/*.txt","path":"escape_link"}`,
		`{"pattern":"**/*.txt","path":"inside_link"}`,
		`{"pattern":"**/*.txt","path":"file.txt"}`,
		`{"pattern":"../secret.txt"}`,
		`{"pattern":"/etc/*"}`,
		`{"pattern":"a\\b"}`,
		`{"pattern":"[unclosed"}`,
		`{"pattern":""}`,
		`{"pattern":"*.txt","max_results":0}`,
		`{"pattern":"*.txt","max_results":501}`,
		`{"pattern":"*.txt","unknown":true}`,
		`[]`,
	}
	for _, raw := range bad {
		if _, err := Execute(context.Background(), llm.ToolCall{Name: GlobName, Arguments: json.RawMessage(raw)}, Options{WorkingDir: root}); err == nil {
			t.Errorf("expected glob error for %s", raw)
		}
	}

	// Cancellation and timeout.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Execute(cancelled, llm.ToolCall{Name: GlobName, Arguments: json.RawMessage(`{"pattern":"*.txt"}`)}, Options{WorkingDir: root}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	expired, cancelExp := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExp()
	if _, err := Execute(expired, llm.ToolCall{Name: GlobName, Arguments: json.RawMessage(`{"pattern":"*.txt"}`)}, Options{WorkingDir: root}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}

func TestApplyPatchMultiFileAndPreflightConflict(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "a.go"), []byte("package app\n\nconst a = 1\nconst b = 2\n"), 0600)
	writeTestFile(t, filepath.Join(root, "old.txt"), []byte("remove me\n"), 0644)

	// Pre-flight conflict on file 2 must leave file 1 completely untouched.
	out, err := execTool(t, root, ApplyPatchName, map[string]any{
		"files": []map[string]any{
			{"path": "a.go", "action": "update", "edits": []map[string]string{{"old_text": "const a = 1", "new_text": "const a = 10"}}},
			{"path": "old.txt", "action": "update", "edits": []map[string]string{{"old_text": "nonexistent", "new_text": "x"}}},
			{"path": "newdir/created.txt", "action": "create", "content": "hello\n"},
		},
	})
	if err == nil {
		t.Fatal("expected preflight conflict error")
	}
	var rep patchReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("invalid report JSON %q: %v", out, err)
	}
	if rep.Applied || len(rep.ChangedFiles) != 0 || len(rep.Results) != 3 ||
		rep.Results[0].Status != "validated" || rep.Results[0].Changed ||
		rep.Results[1].Status != "conflict" || rep.Results[2].Status != "validated" {
		t.Fatalf("unexpected preflight report: %+v", rep)
	}
	if data, _ := os.ReadFile(filepath.Join(root, "a.go")); !strings.Contains(string(data), "const a = 1\n") {
		t.Fatalf("preflight failure modified a.go: %s", data)
	}
	if _, err := os.Stat(filepath.Join(root, "newdir")); !os.IsNotExist(err) {
		t.Fatal("preflight failure created newdir")
	}

	// Duplicate paths in one patch are rejected cleanly.
	if _, err := execTool(t, root, ApplyPatchName, map[string]any{
		"files": []map[string]any{
			{"path": "a.go", "action": "update", "edits": []map[string]string{{"old_text": "const a = 1", "new_text": "const a = 2"}}},
			{"path": "./a.go", "action": "update", "edits": []map[string]string{{"old_text": "const b = 2", "new_text": "const b = 3"}}},
		},
	}); err == nil {
		t.Fatal("expected duplicate path error")
	}

	// Successful multi-file patch: update (2 sequential edits) + create (nested) + delete.
	out, err = execTool(t, root, ApplyPatchName, map[string]any{
		"files": []map[string]any{
			{
				"path":   "a.go",
				"action": "update",
				"edits": []map[string]string{
					{"old_text": "const a = 1", "new_text": "const a = 10"},
					{"old_text": "const a = 10\nconst b = 2", "new_text": "const a = 10\nconst b = 20"},
				},
			},
			{"path": "newdir/sub/created.txt", "action": "create", "content": "fresh file\n"},
			{"path": "old.txt", "action": "delete"},
		},
	})
	if err != nil {
		t.Fatalf("apply_patch failed: %v\n%s", err, out)
	}
	rep = patchReport{}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	wantChanged := []string{"a.go", "newdir/sub/created.txt", "old.txt"}
	if !rep.Applied || !reflect.DeepEqual(rep.ChangedFiles, wantChanged) || rep.Results[0].EditsApplied != 2 {
		t.Fatalf("unexpected success report: %+v", rep)
	}
	aData, err := os.ReadFile(filepath.Join(root, "a.go"))
	if err != nil || string(aData) != "package app\n\nconst a = 10\nconst b = 20\n" {
		t.Fatalf("unexpected a.go: %q %v", aData, err)
	}
	if st, err := os.Stat(filepath.Join(root, "a.go")); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("a.go mode changed: %v %v", st.Mode().Perm(), err)
	}
	if cData, err := os.ReadFile(filepath.Join(root, "newdir/sub/created.txt")); err != nil || string(cData) != "fresh file\n" {
		t.Fatalf("unexpected created.txt: %q %v", cData, err)
	}
	if _, err := os.Stat(filepath.Join(root, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("old.txt was not deleted: %v", err)
	}
}

func TestApplyPatchBinaryAndNewlines(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "good.txt"), []byte("keep\n"), 0644)
	writeTestFile(t, filepath.Join(root, "nul.bin"), []byte("hello\x00world"), 0644)
	writeTestFile(t, filepath.Join(root, "badutf8.bin"), []byte{0xff, 0xfe, 'a', 'b'}, 0644)
	writeTestFile(t, filepath.Join(root, "crlf.txt"), []byte("line1\r\nline2\r\nline3\r\n"), 0644)
	writeTestFile(t, filepath.Join(root, "lf.txt"), []byte("line1\nline2\nline3\n"), 0644)
	writeTestFile(t, filepath.Join(root, "mixed.txt"), []byte("line1\r\nline2\nline3\r\n"), 0644)

	// Binary NUL file rejected without touching good.txt.
	if _, err := execTool(t, root, ApplyPatchName, map[string]any{
		"files": []map[string]any{
			{"path": "good.txt", "action": "update", "edits": []map[string]string{{"old_text": "keep", "new_text": "changed"}}},
			{"path": "nul.bin", "action": "update", "edits": []map[string]string{{"old_text": "hello", "new_text": "bye"}}},
		},
	}); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("expected binary rejection, got %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(root, "good.txt")); string(data) != "keep\n" {
		t.Fatalf("good.txt mutated on binary rejection: %q", data)
	}

	// Invalid UTF-8 file rejected.
	if _, err := execTool(t, root, ApplyPatchName, map[string]any{
		"files": []map[string]any{
			{"path": "badutf8.bin", "action": "update", "edits": []map[string]string{{"old_text": "ab", "new_text": "cd"}}},
		},
	}); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("expected invalid UTF-8 rejection, got %v", err)
	}

	// Binary content rejected on create.
	if _, err := execTool(t, root, ApplyPatchName, map[string]any{
		"files": []map[string]any{
			{"path": "new.bin", "action": "create", "content": "a\x00b"},
		},
	}); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("expected binary create rejection, got %v", err)
	}

	// Pure CRLF file patched with LF edit preserves CRLF throughout.
	if out, err := execTool(t, root, ApplyPatchName, map[string]any{
		"files": []map[string]any{
			{"path": "crlf.txt", "action": "update", "edits": []map[string]string{{"old_text": "line1\nline2", "new_text": "line1\nLINE2"}}},
		},
	}); err != nil {
		t.Fatalf("CRLF-preserving LF patch failed: %v %s", err, out)
	}
	if data, _ := os.ReadFile(filepath.Join(root, "crlf.txt")); string(data) != "line1\r\nLINE2\r\nline3\r\n" {
		t.Fatalf("CRLF was not preserved: %q", data)
	}

	// Pure CRLF file patched with explicit CRLF edit succeeds.
	if out, err := execTool(t, root, ApplyPatchName, map[string]any{
		"files": []map[string]any{
			{"path": "crlf.txt", "action": "update", "edits": []map[string]string{{"old_text": "LINE2\r\nline3", "new_text": "LINE2\r\nLINE3"}}},
		},
	}); err != nil {
		t.Fatalf("explicit CRLF patch failed: %v %s", err, out)
	}
	if data, _ := os.ReadFile(filepath.Join(root, "crlf.txt")); string(data) != "line1\r\nLINE2\r\nLINE3\r\n" {
		t.Fatalf("explicit CRLF result mismatch: %q", data)
	}

	// Mixed line endings with LF edit must fail with line-ending mismatch diagnostic.
	if _, err := execTool(t, root, ApplyPatchName, map[string]any{
		"files": []map[string]any{
			{"path": "mixed.txt", "action": "update", "edits": []map[string]string{{"old_text": "line1\nline2", "new_text": "X\nY"}}},
		},
	}); err == nil || !strings.Contains(err.Error(), "line ending mismatch") {
		t.Fatalf("expected mixed line-ending mismatch, got %v", err)
	}

	// Pure LF file given explicit CRLF edit must fail with line-ending mismatch.
	if _, err := execTool(t, root, ApplyPatchName, map[string]any{
		"files": []map[string]any{
			{"path": "lf.txt", "action": "update", "edits": []map[string]string{{"old_text": "line1\r\nline2", "new_text": "X\r\nY"}}},
		},
	}); err == nil || !strings.Contains(err.Error(), "line ending mismatch") {
		t.Fatalf("expected LF/CRLF mismatch, got %v", err)
	}
}

func TestApplyPatchPathEscapeAndSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "target.txt")
	writeTestFile(t, outsideFile, []byte("outside\n"), 0644)
	writeTestFile(t, filepath.Join(root, "real.txt"), []byte("inside\n"), 0644)
	if err := os.Symlink(outsideFile, filepath.Join(root, "sym_out.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real.txt"), filepath.Join(root, "sym_in.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "sym_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "adir"), 0755); err != nil {
		t.Fatal(err)
	}

	cases := []map[string]any{
		{"path": "../escape.txt", "action": "create", "content": "x"},
		{"path": outsideFile, "action": "update", "edits": []map[string]string{{"old_text": "outside", "new_text": "pwn"}}},
		{"path": "adir/../real.txt", "action": "update", "edits": []map[string]string{{"old_text": "inside", "new_text": "x"}}},
		{"path": "sym_out.txt", "action": "update", "edits": []map[string]string{{"old_text": "outside", "new_text": "pwn"}}},
		{"path": "sym_in.txt", "action": "update", "edits": []map[string]string{{"old_text": "inside", "new_text": "pwn"}}},
		{"path": "sym_out.txt", "action": "delete"},
		{"path": "sym_dir/new.txt", "action": "create", "content": "pwn"},
		{"path": "adir", "action": "delete"},
		{"path": ".", "action": "delete"},
		{"path": "", "action": "create", "content": "x"},
	}
	for _, spec := range cases {
		if _, err := execTool(t, root, ApplyPatchName, map[string]any{"files": []map[string]any{spec}}); err == nil {
			t.Errorf("expected escape/symlink rejection for %+v", spec)
		}
	}
	if data, _ := os.ReadFile(outsideFile); string(data) != "outside\n" {
		t.Fatalf("outside file modified: %q", data)
	}
	if data, _ := os.ReadFile(filepath.Join(root, "real.txt")); string(data) != "inside\n" {
		t.Fatalf("inside file modified through symlink: %q", data)
	}
}

func TestApplyPatchConcurrentModificationAndRollback(t *testing.T) {
	// 1. Concurrent modification detected before commit: zero files changed.
	t.Run("before_commit", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "a.txt"), []byte("a1\n"), 0644)
		writeTestFile(t, filepath.Join(root, "b.txt"), []byte("b1\n"), 0644)
		applyPatchBeforeCommit = func() {
			_ = os.WriteFile(filepath.Join(root, "b.txt"), []byte("b-external\n"), 0644)
		}
		t.Cleanup(func() { applyPatchBeforeCommit = nil })

		out, err := execTool(t, root, ApplyPatchName, map[string]any{
			"files": []map[string]any{
				{"path": "a.txt", "action": "update", "edits": []map[string]string{{"old_text": "a1", "new_text": "a2"}}},
				{"path": "b.txt", "action": "update", "edits": []map[string]string{{"old_text": "b1", "new_text": "b2"}}},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "concurrently") {
			t.Fatalf("expected concurrent modification error, got %v %s", err, out)
		}
		var rep patchReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.Applied || len(rep.ChangedFiles) != 0 || rep.Results[1].Status != "conflict" {
			t.Fatalf("unexpected report: %+v", rep)
		}
		if data, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(data) != "a1\n" {
			t.Fatalf("a.txt should remain unchanged: %q", data)
		}
		if data, _ := os.ReadFile(filepath.Join(root, "b.txt")); string(data) != "b-external\n" {
			t.Fatalf("b.txt external write overwritten: %q", data)
		}
	})

	// 2. Concurrent modification mid-commit: file 1 committed then rolled back cleanly.
	t.Run("mid_commit_rollback", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "a.txt"), []byte("a1\n"), 0644)
		writeTestFile(t, filepath.Join(root, "b.txt"), []byte("b1\n"), 0644)
		applyPatchAfterFile = func(index int, relPath string) {
			if index == 0 {
				_ = os.WriteFile(filepath.Join(root, "b.txt"), []byte("b-race\n"), 0644)
			}
		}
		t.Cleanup(func() { applyPatchAfterFile = nil })

		out, err := execTool(t, root, ApplyPatchName, map[string]any{
			"files": []map[string]any{
				{"path": "a.txt", "action": "update", "edits": []map[string]string{{"old_text": "a1", "new_text": "a2"}}},
				{"path": "b.txt", "action": "update", "edits": []map[string]string{{"old_text": "b1", "new_text": "b2"}}},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "rolled back") {
			t.Fatalf("expected rollback error, got %v %s", err, out)
		}
		var rep patchReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.Applied || !rep.RolledBack || len(rep.ChangedFiles) != 0 ||
			rep.Results[0].Status != "rolled_back" || rep.Results[0].Changed ||
			rep.Results[1].Status != "conflict" {
			t.Fatalf("unexpected rollback report: %+v", rep)
		}
		if data, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(data) != "a1\n" {
			t.Fatalf("a.txt not rolled back: %q", data)
		}
	})

	// 3. Rollback failure explicitly reports remaining changed files.
	t.Run("rollback_failure_reports_changed", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0555 does not block root")
		}
		root := t.TempDir()
		subDir := filepath.Join(root, "sub")
		writeTestFile(t, filepath.Join(subDir, "a.txt"), []byte("a1\n"), 0644)
		writeTestFile(t, filepath.Join(root, "b.txt"), []byte("b1\n"), 0644)
		t.Cleanup(func() { _ = os.Chmod(subDir, 0755) })
		applyPatchAfterFile = func(index int, relPath string) {
			if index == 0 {
				_ = os.Chmod(subDir, 0555)
				_ = os.WriteFile(filepath.Join(root, "b.txt"), []byte("b-race\n"), 0644)
			}
		}
		t.Cleanup(func() { applyPatchAfterFile = nil })

		out, err := execTool(t, root, ApplyPatchName, map[string]any{
			"files": []map[string]any{
				{"path": "sub/a.txt", "action": "update", "edits": []map[string]string{{"old_text": "a1", "new_text": "a2"}}},
				{"path": "b.txt", "action": "update", "edits": []map[string]string{{"old_text": "b1", "new_text": "b2"}}},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "rollback incomplete") {
			t.Fatalf("expected rollback incomplete error, got %v %s", err, out)
		}
		var rep patchReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.Applied || rep.RolledBack || !reflect.DeepEqual(rep.ChangedFiles, []string{"sub/a.txt"}) ||
			rep.Results[0].Status != "changed_rollback_failed" || !rep.Results[0].Changed {
			t.Fatalf("unexpected rollback-failure report: %+v", rep)
		}
	})

	// 4. Real parallel goroutines racing on the same target file leave no temp files
	// and never corrupt the file.
	t.Run("parallel_goroutines", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "shared.txt"), []byte("value=0\n"), 0644)
		var wg sync.WaitGroup
		var succeeded int
		var mu sync.Mutex
		for i := 1; i <= 4; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				_, err := execTool(t, root, ApplyPatchName, map[string]any{
					"files": []map[string]any{
						{"path": "shared.txt", "action": "update", "edits": []map[string]string{{"old_text": "value=0", "new_text": fmt.Sprintf("value=%d", id)}}},
					},
				})
				if err == nil {
					mu.Lock()
					succeeded++
					mu.Unlock()
				}
			}(i)
		}
		wg.Wait()
		if succeeded != 1 {
			t.Fatalf("expected exactly 1 winning concurrent patch, got %d", succeeded)
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "shared.txt" {
			t.Fatalf("leftover temp files after parallel patch: %v", entries)
		}
	})
}

func TestApplyPatchCancellationTimeoutAndBounds(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "a.txt"), []byte("a\n"), 0644)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	raw := json.RawMessage(`{"files":[{"path":"a.txt","action":"update","edits":[{"old_text":"a","new_text":"b"}]}]}`)
	if _, err := Execute(cancelled, llm.ToolCall{Name: ApplyPatchName, Arguments: raw}, Options{WorkingDir: root}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	expired, cancelExp := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExp()
	if _, err := Execute(expired, llm.ToolCall{Name: ApplyPatchName, Arguments: raw}, Options{WorkingDir: root}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}

	// Empty files, too many files, unknown fields, oversized payload.
	if _, err := execTool(t, root, ApplyPatchName, map[string]any{"files": []any{}}); err == nil {
		t.Fatal("accepted empty files")
	}
	tooMany := make([]map[string]any, maxPatchFiles+1)
	for i := range tooMany {
		tooMany[i] = map[string]any{"path": fmt.Sprintf("f%d.txt", i), "action": "create", "content": "x"}
	}
	if _, err := execTool(t, root, ApplyPatchName, map[string]any{"files": tooMany}); err == nil {
		t.Fatal("accepted too many files")
	}
	if _, err := Execute(context.Background(), llm.ToolCall{Name: ApplyPatchName, Arguments: json.RawMessage(`{"files":[],"extra":1}`)}, Options{WorkingDir: root}); err == nil {
		t.Fatal("accepted unknown field")
	}
	huge := `{"files":[{"path":"big.txt","action":"create","content":"` + strings.Repeat("a", maxPatchArgsBytes) + `"}]}`
	if _, err := Execute(context.Background(), llm.ToolCall{Name: ApplyPatchName, Arguments: json.RawMessage(huge)}, Options{WorkingDir: root}); err == nil {
		t.Fatal("accepted oversized arguments")
	}
}
