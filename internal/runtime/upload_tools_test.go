package runtime

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"q-agent/internal/llm"
	"q-agent/internal/redaction"
	"q-agent/internal/state"
	"q-agent/internal/telegram"
)

func uploadFixture(t *testing.T) *uploadTools {
	t.Helper()
	r, _, _ := fixture(t)
	return &uploadTools{root: t.TempDir(), memoryTools: &memoryTools{interactive: true, scheduleTools: &scheduleTools{owner: input(8, -10, 42, 1, "private prompt"), runtime: r, base: noTools{}}}}
}
func TestUploadFormats(t *testing.T) {
	tools := uploadFixture(t)
	var picture bytes.Buffer
	must(t, png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 8, 8))))
	must(t, os.WriteFile(filepath.Join(tools.root, "chart.png"), picture.Bytes(), 0600))
	for _, v := range []struct{ name, tool, kind string }{
		{"report.pdf", "send_file", "document"}, {"report.xlsx", "send_file", "document"}, {"chart.png", "send_photo", "photo"}, {"clip.mp4", "send_video", "video"}, {"silence.mp3", "send_audio", "audio"}, {"silence.m4a", "send_audio", "audio"},
	} {
		t.Run(v.name, func(t *testing.T) {
			original := picture.Bytes()
			if v.kind != "photo" {
				b, err := os.ReadFile("testdata/upload/" + v.name)
				must(t, err)
				original = b
				must(t, os.WriteFile(filepath.Join(tools.root, v.name), b, 0600))
			}
			call := discoveryCall(v.tool, fmt.Sprintf(`{"path":"/workspace/%s","filename":"結果%s","caption":"報表"}`, v.name, filepath.Ext(v.name)))
			got, err := tools.Execute(t.Context(), call)
			must(t, err)
			if got != `{"status":"queued"}` {
				t.Fatal(got)
			}
			again, err := tools.Execute(t.Context(), call)
			must(t, err)
			if !strings.Contains(again, "already_queued") {
				t.Fatal(again)
			}
			store := tools.runtime.Store
			r, ok := store.Pending()
			if !ok || r.Upload == nil || r.Upload.Kind != v.kind || r.Upload.Caption != "報表" || !strings.HasPrefix(r.Upload.Name, "結果") || r.Route.ChatID != -10 || r.Route.TopicID != 42 || r.Route.Text != "" {
				t.Fatal("wrong queued upload")
			}
			must(t, os.WriteFile(filepath.Join(tools.root, v.name), []byte("changed"), 0600))
			b, err := store.UploadBytes(r.ID, *r.Upload)
			must(t, err)
			if !bytes.Equal(b, original) {
				t.Fatal("mutable upload")
			}
			must(t, store.BeginUpload(r.ID))
			must(t, store.FinishUpload(r.ID, ""))
			if _, ok := store.Pending(); ok {
				t.Fatal("duplicate upload")
			}
		})
	}
}

func TestUploadDenied(t *testing.T) {
	tools := uploadFixture(t)
	root := tools.root
	write := func(name, contents string) { must(t, os.WriteFile(filepath.Join(root, name), []byte(contents), 0600)) }
	write(".env", "safe")
	write("credentials.txt", "safe")
	write("a.txt", "api_key=private")
	write("b.txt", "safe")
	write("fake.png", "wrong")
	write("fake.mp4", "wrong")
	write("fake.mp3", "wrong")
	write("empty.pdf", "")
	write("other.txt", "test-literal-value")
	policy, err := redaction.New(redaction.Config{}, []string{"test-literal-value"})
	must(t, err)
	tools.runtime.Options.Redaction = policy
	must(t, os.Symlink(root, filepath.Join(root, "link")))
	must(t, os.Symlink("/etc/passwd", filepath.Join(root, "out.txt")))
	must(t, os.Link(filepath.Join(root, "b.txt"), filepath.Join(root, "hard.txt")))
	write("large.txt", "x")
	must(t, os.Truncate(filepath.Join(root, "large.txt"), state.MaxUploadBytes+1))
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, name := range []string{"[Content_Types].xml", "xl/workbook.xml", "xl/sharedStrings.xml"} {
		w, err := z.Create(name)
		must(t, err)
		_, err = w.Write([]byte("test-literal-value"))
		must(t, err)
	}
	must(t, z.Close())
	write("bad.xlsx", buf.String())
	deny := func(name, raw string) {
		t.Helper()
		if _, err := tools.Execute(t.Context(), discoveryCall(name, raw)); err == nil {
			t.Fatal(raw)
		}
	}
	write("safe.txt", "hello")
	for _, path := range []string{".env", "credentials.txt", "a.txt", "other.txt", "hard.txt", "empty.pdf", "large.txt", "link/safe.txt", "out.txt", "../safe.txt", "/etc/passwd", "bad.xlsx", "fake.png"} {
		deny("send_file", fmt.Sprintf(`{"path":%q}`, path))
	}
	for _, raw := range []string{`{"path":"safe.txt","chat_id":5}`, `{"path":"safe.txt","filename":"../file.txt"}`, `{"path":"safe.txt","filename":"file.pdf"}`, `{"path":"safe.txt","caption":"test-literal-value"}`} {
		deny("send_file", raw)
	}
	deny("send_photo", `{"path":"fake.png"}`)
	deny("send_audio", `{"path":"fake.mp3"}`)
	deny("send_video", `{"path":"fake.mp4"}`)
	const raw = `{"path":"safe.txt"}`
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := tools.Execute(cancelled, discoveryCall("send_file", raw)); err == nil {
		t.Fatal("cancelled")
	}
	tools.interactive = false
	deny("send_file", raw)
	if hasTool(tools.Schemas(), "send_file") {
		t.Fatal("background")
	}
	tools.interactive = true
	tools.owner.ChatID = -999
	deny("send_file", raw)
	if _, ok := tools.runtime.Store.Pending(); ok {
		t.Fatal("unsafe delivery")
	}
}

func TestUploadDiscoverySandbox(t *testing.T) {
	tools := uploadFixture(t)
	tools.root = filepath.Join(tools.root, "rootfs")
	must(t, os.MkdirAll(filepath.Join(tools.root, "workspace"), 0700))
	must(t, os.WriteFile(filepath.Join(tools.root, "workspace", "note.txt"), []byte("note"), 0600))
	d := &discoveryTools{learningTools: &learningTools{base: tools, runtime: tools.runtime, owner: tools.owner}}
	if !hasTool(d.Schemas(), "send_file") || hasTool(d.Schemas(), "send_audio") {
		t.Fatal("unexpected native tools")
	}
	_, err := d.Execute(t.Context(), discoveryCall("send_file", `{"path":"note.txt"}`))
	must(t, err)
	got, err := d.Execute(t.Context(), discoveryCall(toolSearchName, `{"query":"send_audio"}`))
	must(t, err)
	if !strings.Contains(got, "send_audio") {
		t.Fatal(got)
	}
	d.recalled = true
	if _, err := d.Execute(t.Context(), discoveryCall("send_file", `{"path":"note.txt"}`)); err == nil {
		t.Fatal("research lock bypass")
	}
	if got := telegram.SkipLocalPhotos("done ![chart](/workspace/a.png)"); got != "done chart" {
		t.Fatal(got)
	}
}

func TestUploadAgentTurn(t *testing.T) {
	r, _, _ := fixture(t)
	dir := t.TempDir()
	r.Workspaces = &dirWorkspace{dir: dir}
	r.Config.Limits.ToolDiscovery = "always"
	must(t, os.WriteFile(filepath.Join(dir, "result.csv"), []byte("item,total\r\ntea,12\r\n"), 0600))
	var pngData bytes.Buffer
	must(t, png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 8, 8))))
	must(t, os.WriteFile(filepath.Join(dir, "chart.png"), pngData.Bytes(), 0600))
	provider := &learningToolProvider{replies: []llm.Message{
		{ToolCalls: []llm.ToolCall{discoveryCall("send_file", `{"path":"result.csv"}`)}},
		{ToolCalls: []llm.ToolCall{discoveryCall("tool_search", `{"query":"send_photo"}`)}},
		{ToolCalls: []llm.ToolCall{discoveryCall("tool_invoke", `{"name":"send_photo","arguments":{"path":"chart.png"}}`)}},
		{Content: "queued ![chart](chart.png)"},
	}}
	for i := range 3 {
		provider.replies[i].ToolCalls[0].ID = fmt.Sprintf("call_%d", i)
	}
	r.Providers = func(state.Conversation) (llm.Provider, error) { return provider, nil }
	must(t, r.Handle(t.Context(), input(9, 1, 0, 1, "Send the report and chart")))
	r.Wait()
	for _, name := range []string{"result.csv", "chart.png"} {
		item, ok := r.Store.Pending()
		if !ok || item.Upload == nil || item.Upload.Name != name {
			t.Fatalf("expected %s, got %+v", name, item)
		}
		must(t, r.Store.BeginUpload(item.ID))
		must(t, r.Store.FinishUpload(item.ID, ""))
	}
	item, ok := r.Store.Pending()
	if !ok || item.Upload != nil || len(item.Photos) > 0 || !strings.Contains(strings.Join(item.Parts, ""), "queued") {
		t.Fatal("final text missing or duplicate attachment")
	}
}
