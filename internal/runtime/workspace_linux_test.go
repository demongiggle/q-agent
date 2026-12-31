package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"q-agent/internal/host"
	"q-agent/internal/localtools"
)

func TestWorkspaceDiscoveryAndTaskReplay(t *testing.T) {
	u := uploadFixture(t)
	u.base = &host.Runner{Options: localtools.Options{WorkingDir: u.root}}
	plan := &taskTools{viewTools: &viewTools{uploadTools: u}}
	d := &discoveryTools{learningTools: &learningTools{base: plan, runtime: u.runtime, owner: u.owner}}
	ctx := t.Context()
	file := filepath.Join(u.root, "report.txt")
	must(t, os.WriteFile(file, []byte("old"), 0600))
	invoke := func(name, args string) string {
		t.Helper()
		d.Schemas()
		out, err := d.Execute(ctx, discoveryCall(name, args))
		must(t, err)
		return out
	}
	invoke("update_plan", `{"title":"report","steps":[{"text":"update"}]}`)
	for _, name := range []string{"glob", "apply_patch"} {
		if hasTool(d.Schemas(), name) {
			t.Fatal("expected deferred tool", name)
		}
		invoke(toolSearchName, `{"query":"`+name+`"}`)
	}
	const lookup = `{"name":"glob","arguments":{"pattern":"**/*.txt"}}`
	const patch = `{"name":"apply_patch","arguments":{"edits":[{"path":"report.txt","old_text":"old","new_text":"new"}]}}`
	if !strings.Contains(invoke(toolInvokeName, lookup), "report.txt") {
		t.Fatal("missing report")
	}
	if !strings.Contains(invoke(toolInvokeName, patch), "updated") {
		t.Fatal("patch failed")
	}
	invoke(toolInvokeName, lookup)
	detail, err := u.runtime.Store.Task(u.owner, u.taskID)
	must(t, err)
	if len(detail.Operations) != 1 || detail.Operations[0] != "apply_patch executed" {
		t.Fatal(detail.Operations)
	}
	if _, err := d.Execute(ctx, discoveryCall(toolInvokeName, patch)); err == nil || !strings.Contains(err.Error(), "already recorded") {
		t.Fatal(err)
	}
}

func TestDocumentDiscoveryAndDelivery(t *testing.T) {
	u := uploadFixture(t)
	u.base = &host.Runner{Options: localtools.Options{WorkingDir: u.root}}
	plan := &taskTools{viewTools: &viewTools{uploadTools: u}}
	d := &discoveryTools{learningTools: &learningTools{base: plan, runtime: u.runtime, owner: u.owner}}
	input, err := os.ReadFile("testdata/upload/report.xlsx")
	must(t, err)
	must(t, os.WriteFile(filepath.Join(u.root, "tea.xlsx"), input, 0400))
	invoke := func(name, args string) string {
		t.Helper()
		d.Schemas()
		out, err := d.Execute(t.Context(), discoveryCall(name, args))
		must(t, err)
		return out
	}
	invoke("update_plan", `{"title":"tea","steps":[{"text":"report"}]}`)
	if hasTool(d.Schemas(), "read_document") {
		t.Fatal("expected deferred tool")
	}
	invoke(toolSearchName, `{"query":"read_document"}`)
	const lookup = `{"name":"read_document","arguments":{"path":"tea.xlsx","sheet":"Sheet","range":"A2:B2"}}`
	result := invoke(toolInvokeName, lookup)
	if result != invoke(toolInvokeName, lookup) || !strings.Contains(result, `"location":"B2","text":"5"`) || !strings.Contains(result, "Tea") {
		t.Fatal(result)
	}
	invoke("write", `{"path":"summary.txt","content":"Tea 5 (tea.xlsx Sheet!B2)"}`)
	invoke("send_file", `{"path":"summary.txt"}`)
	reply, ok := u.runtime.Store.Pending()
	if !ok || reply.Upload == nil || reply.Upload.Name != "summary.txt" || reply.Route.ChatID != u.owner.ChatID || reply.Route.TopicID != u.owner.TopicID {
		t.Fatal("wrong delivery")
	}
}
