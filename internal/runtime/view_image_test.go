package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"q-agent/internal/agent"
	"q-agent/internal/llm"
)

func chartPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, w, h))
	im.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	must(t, png.Encode(&buf, im))
	return buf.Bytes()
}

func TestViewImageChecks(t *testing.T) {
	tools := uploadFixture(t)
	provider := &learningToolProvider{}
	v := &viewTools{uploadTools: tools, provider: provider, model: "qwen3", vision: false}
	write := func(name string, data []byte) { must(t, os.WriteFile(filepath.Join(tools.root, name), data, 0600)) }
	chart := chartPNG(t, 3072, 64)
	write("chart.png", chart)
	call := discoveryCall(viewImageName, `{"path":"/workspace/chart.png"}`)
	deny := func(ctx context.Context, raw string) {
		t.Helper()
		if _, err := v.Execute(ctx, discoveryCall(viewImageName, raw)); err == nil || len(v.pending) != 0 {
			t.Fatalf("unexpected view for %s", raw)
		}
	}
	if hasTool(v.Schemas(), viewImageName) {
		t.Fatal("text-only model")
	}
	deny(t.Context(), string(call.Arguments))
	v.model = "qwen3-vl:8b"
	v.vision = llm.SupportsImageInput(provider, v.model)
	if !hasTool(v.Schemas(), viewImageName) {
		t.Fatal("vision model")
	}
	write("wrong.jpg", chart)
	write("bad.png", chart[:len(chart)-20])
	write("large.png", chartPNG(t, 4001, 4000))
	write("secret.png", chart)
	write("meta.png", append(chart, []byte("api_key=testvalue")...))
	write("bytes.png", []byte{1})
	must(t, os.Truncate(filepath.Join(tools.root, "bytes.png"), 11<<20))
	must(t, os.Symlink(filepath.Join(tools.root, "chart.png"), filepath.Join(tools.root, "link.png")))
	for _, name := range []string{"../chart.png", "/etc/chart.png", "link.png", "bad.png", "large.png", "wrong.jpg", "bytes.png", "secret.png", "meta.png"} {
		deny(t.Context(), `{"path":"`+name+`"}`)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	deny(cancelled, string(call.Arguments))
	tools.interactive = false
	deny(t.Context(), string(call.Arguments))
	tools.interactive = true
	tools.owner.ChatID = -1234
	deny(t.Context(), string(call.Arguments))
	tools.owner.ChatID = -10
	result, err := v.Execute(t.Context(), call)
	must(t, err)
	if !strings.Contains(result, `"original_width":3072`) {
		t.Fatal(result)
	}
	var jpegData bytes.Buffer
	must(t, jpeg.Encode(&jpegData, image.NewRGBA(image.Rect(0, 0, 32, 32)), nil))
	write("second.jpg", jpegData.Bytes())
	_, err = v.Execute(t.Context(), discoveryCall(viewImageName, `{"path":"second.jpg"}`))
	must(t, err)
	images := v.takeImages()
	if len(images) != 2 || len(v.takeImages()) != 0 {
		t.Fatal("image batch")
	}
	im, err := png.Decode(bytes.NewReader(images[0].Data))
	must(t, err)
	if im.Bounds().Dx() != 1536 || im.Bounds().Dy() != 32 {
		t.Fatal(im.Bounds())
	}
	deny(t.Context(), string(call.Arguments))
}

type imageErrorProvider struct{ learningToolProvider }

func (p *imageErrorProvider) Complete(ctx context.Context, req llm.Request, cb llm.StreamCallback) (llm.Response, error) {
	if len(p.requests) == 0 {
		return p.learningToolProvider.Complete(ctx, req, cb)
	}
	last := req.Messages[len(req.Messages)-1]
	if !last.Untrusted || last.Origin != viewImageName || len(last.Images) != 1 || req.Messages[len(req.Messages)-2].Role != "tool" {
		return llm.Response{}, errors.New("missing image")
	}
	p.requests = append(p.requests, req)
	return llm.Response{}, errors.New(base64.StdEncoding.EncodeToString(last.Images[0].Data))
}

func TestViewImageNoHistoryOrLog(t *testing.T) {
	u := uploadFixture(t)
	must(t, os.WriteFile(filepath.Join(u.root, "chart.png"), chartPNG(t, 64, 64), 0600))
	p := &imageErrorProvider{}
	p.replies = []llm.Message{{ToolCalls: []llm.ToolCall{discoveryCall(viewImageName, `{"path":"chart.png"}`)}}}
	v := &viewTools{uploadTools: u, model: "llava", vision: true, provider: p}
	var logs bytes.Buffer
	result, err := agent.Run(t.Context(), p, v, nil, "inspect", agent.Options{Model: v.model, Logger: log.New(&logs, "", 0), TakeToolImages: v.takeImages})
	if err == nil || len(p.requests) != 2 {
		t.Fatal("image request did not reach provider")
	}
	raw, e := json.Marshal(p.requests)
	must(t, e)
	if strings.Contains(logs.String()+result.Progress+err.Error()+string(raw), "iVBORw0KGgo") || len(result.Steers) > 0 {
		t.Fatal("image data escaped")
	}
}

type visionHTTP func(*http.Request) (*http.Response, error)

func (f visionHTTP) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestViewImageOtherProviders(t *testing.T) {
	for _, tc := range []struct{ provider, model, path string }{
		{"ollama", "private-vision:latest", "/api/chat"},
		{"openai", "custom-vision", "/chat/completions"},
		{"opencode-go", "kimi-k2.5", "/chat/completions"},
		{"opencode-go", "qwen3.5-plus", "/messages"},
		{"opencode-go", "gpt-5.6-luna", "/responses"},
	} {
		t.Run(tc.provider+tc.path, func(t *testing.T) {
			u := uploadFixture(t)
			data := chartPNG(t, 24, 12)
			must(t, os.WriteFile(filepath.Join(u.root, "chart.png"), data, 0600))
			calls := 0
			cfg := llm.Config{ImageCapabilities: &llm.ImageCapabilities{}, BaseURL: "https://model.test", HTTP: visionHTTP(func(req *http.Request) (*http.Response, error) {
				response := func(s string) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(s))}, nil
				}
				switch req.URL.Path {
				case "/api/tags":
					return response(`{"models":[{"name":"private-vision:latest"},{"name":"llava","capabilities":["completion"]}]}`)
				case "/api/show":
					return response(`{"capabilities":["vision","tools"]}`)
				case "/models":
					return response(`{"data":[{"id":"custom-vision","architecture":{"input_modalities":["text","image"]}},{"id":"gpt-4o","input_modalities":["text"]},{"id":"bad","modalities":1}]}`)
				}
				if req.URL.Path != tc.path {
					t.Fatalf("unexpected route %s", req.URL.Path)
				}
				raw, err := io.ReadAll(req.Body)
				must(t, err)
				calls++
				if calls == 2 {
					encoded := base64.StdEncoding.EncodeToString(data)
					prefix := "data:image/png;base64,"
					switch tc.path {
					case "/api/chat":
						prefix = `"images":["`
					case "/messages":
						prefix = `"data":"`
					}
					if !bytes.Contains(raw, []byte(prefix+encoded)) || !bytes.Contains(raw, []byte("original_width")) {
						t.Fatal("missing preview or tool result")
					}
					switch tc.path {
					case "/api/chat":
						return response(`{"message":{"content":"done"},"done":true}`)
					case "/messages":
						return response(`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"done"}}`)
					case "/responses":
						return response(`data: {"type":"response.output_text.delta","delta":"done"}`)
					default:
						return response(`data: {"choices":[{"delta":{"content":"done"}}]}`)
					}
				}
				if calls != 1 || !bytes.Contains(raw, []byte("view_image")) {
					t.Fatal("missing tool or extra request")
				}
				switch tc.path {
				case "/api/chat":
					return response(`{"message":{"tool_calls":[{"function":{"name":"view_image","arguments":{"path":"chart.png"}}}]},"done":true}`)
				case "/messages":
					return response(`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"c","name":"view_image","input":{"path":"chart.png"}}}`)
				case "/responses":
					return response(`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"c","name":"view_image","arguments":"{\"path\":\"chart.png\"}"}}`)
				default:
					return response(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"view_image","arguments":"{\"path\":\"chart.png\"}"}}]}}]}`)
				}
			})}
			if tc.provider != "opencode-go" {
				selector, err := llm.New(tc.provider, cfg)
				must(t, err)
				_, err = selector.(llm.ModelLister).Models(t.Context())
				must(t, err)
			}
			p, err := llm.New(tc.provider, cfg)
			must(t, err)
			if (tc.provider == "ollama" && llm.SupportsImageInput(p, "llava")) || (tc.provider == "openai" && llm.SupportsImageInput(p, "gpt-4o")) {
				t.Fatal("explicit text-only capability ignored")
			}
			v := &viewTools{uploadTools: u, provider: p, model: tc.model, vision: llm.SupportsImageInput(p, tc.model)}
			result, err := agent.Run(t.Context(), p, v, nil, "inspect", agent.Options{Model: tc.model, MaxSteps: 2, TakeToolImages: v.takeImages})
			must(t, err)
			if result.Answer != "done" || calls != 2 {
				t.Fatal("incomplete image turn")
			}
		})
	}
}
