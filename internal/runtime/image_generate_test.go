package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"q-agent/internal/config"
)

func imageFixture(t *testing.T) *uploadTools {
	t.Helper()
	u := uploadFixture(t)
	u.runtime.Config.ImageGeneration = config.ImageGeneration{Provider: "openai", Model: "gpt-image-1-mini", ChatID: -10, UserID: 1, TopicID: 42}
	u.runtime.Sink = &confirmSink{}
	t.Setenv(imageKeyEnv, fixtureToken)
	u.generation.transport = mediaMock(func(*http.Request) (*http.Response, error) {
		t.Error("unexpected paid request")
		return nil, errGeneration
	})
	return u
}

func imageReply(data []byte) *http.Response {
	body, _ := json.Marshal(map[string]any{"data": []any{map[string]any{"b64_json": data, "revised_prompt": fixtureToken}}})
	return mediaReply("application/json", body)
}

func TestImageGenerationDelivery(t *testing.T) {
	for _, format := range []string{"png", "jpeg"} {
		t.Run(format, func(t *testing.T) {
			u := imageFixture(t)
			data := chartPNG(t, 1024, 1024)
			if format == "jpeg" {
				u.root = filepath.Join(u.root, "rootfs")
				u.runtime.Workspaces = &sandboxWorkspace{root: u.root}
				var buf bytes.Buffer
				must(t, jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1024, 1024)), nil))
				data = buf.Bytes()
			}
			calls := 0
			u.generation.transport = mediaMock(func(r *http.Request) (*http.Response, error) {
				calls++
				var body map[string]any
				if r.Method != "POST" || r.URL.String() != "https://api.openai.com/v1/images/generations" || r.Header.Get("Authorization") != "Bearer "+fixtureToken || r.GetBody != nil || json.NewDecoder(r.Body).Decode(&body) != nil ||
					body["prompt"] != "山與海" || body["n"] != float64(1) || body["quality"] != "low" || body["size"] != "1024x1024" || body["output_format"] != format || body["model"] != "gpt-image-1-mini" {
					t.Error("invalid generation request")
				}
				return imageReply(data), nil
			})
			call := discoveryCall(imageGenerateName, `{"prompt":"山與海","format":"`+format+`"}`)
			out := mediaApproval(t, u, call, true)
			var result struct {
				Path, Format         string
				Width, Height, Bytes int
			}
			must(t, json.Unmarshal([]byte(out), &result))
			if result.Width != 1024 || result.Height != 1024 || result.Bytes != len(data) || result.Format != format || !strings.HasPrefix(result.Path, "inbox/image-") || strings.Contains(out, fixtureToken) {
				t.Fatal(out)
			}
			if _, ok := u.runtime.Store.Pending(); ok {
				t.Fatal("automatic delivery")
			}
			if !hasTool(u.Schemas(), imageGenerateName) {
				t.Fatal("schema changed")
			}
			if _, err := u.Execute(t.Context(), call); err == nil || calls != 1 {
				t.Fatal("duplicate charge")
			}
			v := &viewTools{uploadTools: u, provider: &learningToolProvider{}, model: "qwen3-vl:8b", vision: true}
			args := fmt.Sprintf(`{"path":%q}`, result.Path)
			_, err := v.Execute(t.Context(), discoveryCall(viewImageName, args))
			must(t, err)
			if len(v.takeImages()) != 1 {
				t.Fatal("no preview")
			}
			_, err = v.Execute(t.Context(), discoveryCall("send_photo", args))
			must(t, err)
			r, ok := u.runtime.Store.Pending()
			if !ok || r.Upload == nil || r.Upload.Kind != "photo" || r.Route.ChatID != -10 || r.Route.TopicID != 42 {
				t.Fatal("wrong delivery")
			}
		})
	}
}

func TestImageGenerationDenied(t *testing.T) {
	u := imageFixture(t)
	call := discoveryCall(imageGenerateName, `{"prompt":"test"}`)
	deny := func() {
		t.Helper()
		if hasTool(u.Schemas(), imageGenerateName) {
			t.Fatal("schema visible")
		}
		if _, err := u.Execute(t.Context(), call); err == nil {
			t.Fatal("access granted")
		}
	}
	u.interactive = false
	deny()
	u.interactive = true
	u.owner.UserID++
	deny()
	u.owner.UserID--
	u.owner.TopicID++
	deny()
	u.owner.TopicID--
	u.owner.ChatID = -20
	deny()
	u.owner.ChatID = -10
	g := &u.runtime.Config.ImageGeneration
	g.Provider = "chatgpt"
	deny()
	g.Provider = "openai"
	g.Model = "unknown"
	deny()
	g.Model = "gpt-image-1.5"
	t.Setenv(imageKeyEnv, "")
	deny()
	t.Setenv(imageKeyEnv, fixtureToken)
	for _, arg := range []string{`"size":"4096x4096"`, `"format":"webp"`, `"n":2`, `"n":0`, `"quality":"high"`, `"model":"other"`, `"path":"../file"`} {
		if _, err := u.Execute(t.Context(), discoveryCall(imageGenerateName, `{"prompt":"test",`+arg+`}`)); err == nil {
			t.Fatal(arg)
		}
	}
	for _, prompt := range []string{" ", strings.Repeat("字", 1001), fixtureToken} {
		if _, err := u.Execute(t.Context(), discoveryCall(imageGenerateName, fmt.Sprintf(`{"prompt":%q}`, prompt))); err == nil {
			t.Fatal("invalid prompt accepted")
		}
	}
	if out := mediaApproval(t, u, call, false); out != `{"sent":false}` {
		t.Fatal(out)
	}
}

func TestImageGenerationFailures(t *testing.T) {
	for _, mode := range []string{"quota", "redirect", "malformed", "wrong_size", "truncated", "oversize", "url"} {
		t.Run(mode, func(t *testing.T) {
			u := imageFixture(t)
			calls := 0
			small := chartPNG(t, 64, 64)
			full := chartPNG(t, 1024, 1024)
			u.generation.transport = mediaMock(func(*http.Request) (*http.Response, error) {
				calls++
				res := mediaReply("application/json", []byte(fixtureToken))
				switch mode {
				case "quota":
					res.StatusCode = 429
				case "redirect":
					res.StatusCode = 307
					res.Header.Set("Location", "https://example.com")
				case "wrong_size":
					res = imageReply(small)
				case "truncated":
					res = imageReply(full[:len(full)-16])
				case "oversize":
					res.ContentLength = maxImageResponse + 1
				case "url":
					res = mediaReply("application/json", []byte(`{"data":[{"url":"https://example.com"}]}`))
				}
				return res, nil
			})
			call := discoveryCall(imageGenerateName, `{"prompt":"test"}`)
			out, err := mediaAttempt(t, u, call, true)
			if err == nil || strings.Contains(err.Error()+out, fixtureToken) || mode == "quota" && !errors.Is(err, errImageQuota) {
				t.Fatal("unsafe failure")
			}
			if _, err = u.Execute(t.Context(), call); err == nil || calls != 1 {
				t.Fatal("replayed")
			}
			if _, err = os.Stat(filepath.Join(u.root, "inbox")); !os.IsNotExist(err) {
				t.Fatal("wrote invalid output")
			}
		})
	}
}
func TestImageGenerationCancellation(t *testing.T) {
	u := imageFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := u.Execute(ctx, discoveryCall(imageGenerateName, `{"prompt":"test"}`)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	u.generation.transport = mediaMock(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ctx, cancel = context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	if _, err := u.generation.request(ctx, fixtureToken, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
