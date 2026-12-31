package sandbox

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"q-agent/internal/llm"
	"q-agent/internal/localtools"
)

func TestSandboxSchemasAndWorkerFramingForGlobAndApplyPatch(t *testing.T) {
	runner := &Runner{}
	schemas := runner.Schemas()
	var sawGlob, sawPatch bool
	for _, s := range schemas {
		if s.Name == localtools.GlobName {
			sawGlob = true
		}
		if s.Name == localtools.ApplyPatchName {
			sawPatch = true
		}
	}
	if !sawGlob || !sawPatch {
		t.Fatalf("sandbox runner missing glob=%v apply_patch=%v", sawGlob, sawPatch)
	}

	// Simulate the worker's exact Request/Response round-trip against a chat
	// workspace rootfs (/workspace) to verify serialization, containment, and
	// error+report preservation across the sandbox boundary.
	rootfs := t.TempDir()
	ws := filepath.Join(rootfs, "workspace")
	if err := os.MkdirAll(filepath.Join(ws, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "src", "main.go"), []byte("package main\nconst v = 1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, "etc-secret"), []byte("outside-workspace\n"), 0644); err != nil {
		t.Fatal(err)
	}

	roundTrip := func(call llm.ToolCall) (string, error) {
		rawReq, err := json.Marshal(localtools.Request{Call: call})
		if err != nil {
			t.Fatal(err)
		}
		var req localtools.Request
		if err := json.Unmarshal(rawReq, &req); err != nil {
			t.Fatal(err)
		}
		out, execErr := localtools.Execute(context.Background(), req.Call, localtools.Options{WorkingDir: ws})
		resp := localtools.Response{Output: out}
		if execErr != nil {
			resp.Error = localtools.Limit(execErr.Error())
		}
		rawResp, err := json.Marshal(resp)
		if err != nil {
			t.Fatal(err)
		}
		var decoded localtools.Response
		if err := json.Unmarshal(rawResp, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.Error != "" {
			return decoded.Output, os.ErrInvalid
		}
		return decoded.Output, nil
	}

	out, err := roundTrip(llm.ToolCall{Name: localtools.GlobName, Arguments: json.RawMessage(`{"pattern":"**/*.go"}`)})
	if err != nil || !strings.Contains(out, `"src/main.go"`) {
		t.Fatalf("sandbox glob roundtrip: %s %v", out, err)
	}
	// Path escape from /workspace to rootfs parent is rejected while preserving JSON report.
	out, err = roundTrip(llm.ToolCall{Name: localtools.ApplyPatchName, Arguments: json.RawMessage(`{"files":[{"path":"../etc-secret","action":"update","edits":[{"old_text":"outside","new_text":"pwn"}]}]}`)})
	if err == nil || !strings.Contains(out, `"applied":false`) || !strings.Contains(out, `escapes workspace`) {
		t.Fatalf("sandbox escape not rejected with report: %s %v", out, err)
	}
	// Valid patch succeeds and stays inside /workspace.
	out, err = roundTrip(llm.ToolCall{Name: localtools.ApplyPatchName, Arguments: json.RawMessage(`{"files":[{"path":"src/main.go","action":"update","edits":[{"old_text":"const v = 1","new_text":"const v = 2"}]}]}`)})
	if err != nil || !strings.Contains(out, `"applied":true`) {
		t.Fatalf("sandbox apply_patch roundtrip: %s %v", out, err)
	}
}
