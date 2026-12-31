package sandbox

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"q-agent/internal/llm"
	"q-agent/internal/localtools"
)

func TestWorkspaceWorkerProtocol(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "workspace")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(parent, filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"outside", "workspace/inside.txt"} {
		if err := os.WriteFile(filepath.Join(parent, p), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	call := func(name string, args any) localtools.Response {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		req := localtools.Request{Call: llm.ToolCall{Name: name, Arguments: raw}}
		var in, out bytes.Buffer
		if err := json.NewEncoder(&in).Encode(req); err != nil {
			t.Fatal(err)
		}
		if err := runToolRequest(&in, &out, dir); err != nil {
			t.Fatal(err)
		}
		var resp localtools.Response
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if resp := call("glob", map[string]string{"pattern": "**/*.txt"}); resp.Error != "" || !strings.Contains(resp.Output, "inside.txt") {
		t.Fatal(resp)
	}
	for _, p := range []string{"../outside", "alias/outside", "inside.txt"} {
		resp := call("apply_patch", map[string]any{"edits": []map[string]string{{"path": p, "old_text": "old", "new_text": "new"}}})
		if (resp.Error == "") != (p == "inside.txt") {
			t.Fatal(p, resp)
		}
	}
	for p, want := range map[string]string{"outside": "old", "workspace/inside.txt": "new"} {
		if got, err := os.ReadFile(filepath.Join(parent, p)); err != nil || string(got) != want {
			t.Fatal(p, err)
		}
	}
}
