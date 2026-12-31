package runtime

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"q-agent/internal/agent"
	"q-agent/internal/host"
	"q-agent/internal/learning"
	"q-agent/internal/llm"
	"q-agent/internal/localtools"
	"q-agent/internal/mcpclient"
	"q-agent/internal/state"
)

func TestGlobAndApplyPatchDiscoverySecurityAndChaining(t *testing.T) {
	r, _, _ := fixture(t)
	r.Config.Limits.ToolDiscovery = "always"
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "one.go"), []byte("package pkg\nconst One = 1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "two.go"), []byte("package pkg\nconst Two = 2\n"), 0644); err != nil {
		t.Fatal(err)
	}

	r.Workspaces = &dirWorkspace{dir: root}
	r.Tools = func(dir string) agent.Tools {
		return &host.Runner{Options: localtools.Options{WorkingDir: dir}}
	}

	p := &learningToolProvider{replies: []llm.Message{
		{ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: toolSearchName, Arguments: json.RawMessage(`{"query":"glob"}`)},
			{ID: "c2", Name: toolSearchName, Arguments: json.RawMessage(`{"query":"apply_patch"}`)},
		}},
		{ToolCalls: []llm.ToolCall{
			{ID: "c3", Name: toolInvokeName, Arguments: json.RawMessage(`{"name":"glob","arguments":{"pattern":"**/*.go"}}`)},
		}},
		{ToolCalls: []llm.ToolCall{
			{ID: "c4", Name: toolInvokeName, Arguments: json.RawMessage(`{"name":"apply_patch","arguments":{"files":[{"path":"pkg/one.go","action":"update","edits":[{"old_text":"const One = 1","new_text":"const One = 10"}]},{"path":"pkg/two.go","action":"update","edits":[{"old_text":"const Two = 2","new_text":"const Two = 20"}]}]}}`)},
		}},
		{Content: "Updated both Go files."},
	}}
	r.Providers = func(state.Conversation) (llm.Provider, error) { return p, nil }

	owner := input(20, 1, 0, 1, "Find Go files and multiply constants by 10")
	must(t, r.Handle(t.Context(), owner))
	r.Wait()

	if len(p.requests) != 4 {
		t.Fatalf("expected 4 model steps, got %d", len(p.requests))
	}
	firstTools, err := json.Marshal(p.requests[0].Tools)
	must(t, err)
	for i, req := range p.requests {
		if hasTool(req.Tools, localtools.GlobName) || hasTool(req.Tools, localtools.ApplyPatchName) {
			t.Fatalf("step %d leaked deferred tools into native schemas", i)
		}
		if !hasTool(req.Tools, toolSearchName) || !hasTool(req.Tools, toolInvokeName) {
			t.Fatalf("step %d missing discovery tools", i)
		}
		gotTools, err := json.Marshal(req.Tools)
		must(t, err)
		if string(gotTools) != string(firstTools) {
			t.Fatalf("step %d changed wire tool schemas", i)
		}
	}

	oneData, err := os.ReadFile(filepath.Join(root, "pkg", "one.go"))
	must(t, err)
	twoData, err := os.ReadFile(filepath.Join(root, "pkg", "two.go"))
	must(t, err)
	if !strings.Contains(string(oneData), "const One = 10") || !strings.Contains(string(twoData), "const Two = 20") {
		t.Fatalf("files not updated: %q %q", oneData, twoData)
	}
}

func TestGlobAndApplyPatchDiscoveryDenialsAndLock(t *testing.T) {
	r, _, _ := fixture(t)
	r.Config.Limits.ToolDiscovery = "always"
	root := t.TempDir()
	runner := &host.Runner{Options: localtools.Options{WorkingDir: root}}

	// Unauthorized user cannot discover or invoke glob/apply_patch.
	unauth := &discoveryTools{learningTools: &learningTools{base: runner, runtime: r, owner: input(1, 999, 0, 999, "")}}
	unauth.StartTask(t.Context(), nil)
	defer unauth.CloseTask()
	if len(unauth.Schemas()) != 0 {
		t.Fatalf("unauthorized user saw schemas: %+v", unauth.Schemas())
	}
	if _, err := unauth.Execute(t.Context(), discoveryCall(localtools.GlobName, `{"pattern":"*"}`)); err == nil {
		t.Fatal("unauthorized user ran glob")
	}
	if _, err := unauth.Execute(t.Context(), discoveryCall(toolInvokeName, `{"name":"apply_patch","arguments":{"files":[]}}`)); err == nil {
		t.Fatal("unauthorized user ran apply_patch")
	}

	// Authorized user: direct calls and invoke-before-search are denied; post-recall locks both.
	owner := input(2, 1, 0, 1, "")
	lt := &learningTools{base: runner, runtime: r, owner: owner}
	d := &discoveryTools{learningTools: lt}
	d.StartTask(t.Context(), nil)
	defer d.CloseTask()
	d.Schemas()
	for _, call := range []llm.ToolCall{
		discoveryCall(localtools.GlobName, `{"pattern":"*"}`),
		discoveryCall(localtools.ApplyPatchName, `{"files":[]}`),
		discoveryCall(toolInvokeName, `{"name":"glob","arguments":{"pattern":"*"}}`),
		discoveryCall(toolInvokeName, `{"name":"apply_patch","arguments":{"files":[]}}`),
	} {
		if _, err := d.Execute(t.Context(), call); err == nil {
			t.Fatalf("expected denial for %s %s", call.Name, call.Arguments)
		}
	}

	// Lock via learning_recall: discovery catalog empties and direct/invoke fail.
	lt.recalled = true
	if len(d.Schemas()) != 0 {
		t.Fatal("recalled lock did not hide deferred tools")
	}
	if _, err := lt.Execute(t.Context(), discoveryCall(localtools.GlobName, `{"pattern":"*"}`)); !errors.Is(err, learning.ErrDenied) {
		t.Fatalf("expected ErrDenied for glob after recall, got %v", err)
	}
	if _, err := lt.Execute(t.Context(), discoveryCall(localtools.ApplyPatchName, `{"files":[]}`)); !errors.Is(err, learning.ErrDenied) {
		t.Fatalf("expected ErrDenied for apply_patch after recall, got %v", err)
	}
}

func TestGlobAndApplyPatchMCPReserved(t *testing.T) {
	reserved := mcpclient.ReservedSet(mcpclient.ToolNames(localtools.Schemas())...)
	for _, name := range []string{localtools.GlobName, localtools.ApplyPatchName} {
		if !reserved[name] {
			t.Fatalf("MCP reserved set missing %q", name)
		}
	}
}
