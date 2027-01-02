package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"mime"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"q-agent/internal/llm"
	"q-agent/internal/localtools"
	"q-agent/internal/telegram"
)

const (
	imageGenerateName = "image_generate"
	imageKeyEnv       = "Q_AGENT_IMAGE_API_KEY"
	maxImageResponse  = 14 << 20
)

// The configured GPT Image models share this bounded subset of capabilities.
var generationSizes = []string{"1024x1024", "1536x1024", "1024x1536"}
var generationFormats = []string{"png", "jpeg"}
var errGeneration = errors.New("image generation unavailable or invalid parameters")
var errGenerationFailed = errors.New("image generation failed or invalid response, charges possible, do not retry")
var errImageQuota = errors.New("image generation rate limit or quota reached, do not retry")

type imageGenerationState struct {
	attempted bool
	transport http.RoundTripper
}

func (t *uploadTools) imageGenerationAllowed() bool {
	g := t.runtime.Config.ImageGeneration
	_, ok := t.runtime.Sink.(approvalSink)
	return ok && t.enabledForUpload() && g.Valid() && !t.runtime.disabled(t.owner, "image") && g.ChatID == t.owner.ChatID &&
		g.TopicID == t.owner.TopicID && g.UserID == t.owner.UserID && bearerValue.MatchString(os.Getenv(imageKeyEnv))
}

func (t *uploadTools) imageGenerationSchema() llm.Tool {
	return llm.Tool{Name: imageGenerateName, Description: "Generate one workspace image with " + t.runtime.Config.ImageGeneration.Model + " at low quality. Paid, requires Telegram approval. Once per turn. Returns a path for view_image or send_photo.", Parameters: object(map[string]any{
		"prompt": map[string]any{"type": "string", "minLength": 1, "maxLength": 1000},
		"size":   map[string]any{"type": "string", "enum": generationSizes, "description": "Default 1024x1024"},
		"format": map[string]any{"type": "string", "enum": generationFormats, "description": "Default png"},
		"n":      map[string]any{"type": "integer", "enum": []int{1}},
	}, "prompt")}
}

type imageRequest struct {
	Prompt string `json:"prompt"`
	Size   string `json:"size"`
	Format string `json:"format"`
	N      int    `json:"n"`
}

func (t *uploadTools) generateImage(ctx context.Context, call llm.ToolCall) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !t.imageGenerationAllowed() || t.generation.attempted || len(call.Arguments) > 8192 || !utf8.Valid(call.Arguments) {
		return "", errGeneration
	}
	a := imageRequest{Size: generationSizes[0], Format: generationFormats[0], N: 1}
	key := os.Getenv(imageKeyEnv)
	policy := t.runtime.Options.Redaction.WithValues([]string{key})
	if decodeArguments(call.Arguments, &a) != nil || a.N != 1 || !slices.Contains(generationSizes, a.Size) ||
		!slices.Contains(generationFormats, a.Format) || strings.TrimSpace(a.Prompt) == "" ||
		utf8.RuneCountInString(a.Prompt) > 1000 || policy.ContainsSecret(a.Prompt) ||
		strings.IndexFunc(a.Prompt, func(r rune) bool { return unicode.IsControl(r) && r != '\n' || unicode.Is(unicode.Cf, r) }) >= 0 {
		return "", errGeneration
	}

	// Bind approval to the exact arguments, model, scope and credential. Never
	// advertise a different schema on a continuation after consuming the attempt.
	grant := t.runtime.Config.ImageGeneration
	t.generation.attempted = true
	preview := fmt.Sprintf("付費 OpenAI 圖片生成（%s），依提示詞與圖片用量計費。\n1 張，%s，%s，品質 low。將送出以下提示詞並存入工作區。\n%s", grant.Model, a.Size, a.Format, a.Prompt)
	ok, err := t.confirmAPI(ctx, preview)
	if err != nil {
		return "", err
	}
	if !ok {
		return `{"sent":false}`, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !t.imageGenerationAllowed() || grant != t.runtime.Config.ImageGeneration || key != os.Getenv(imageKeyEnv) {
		return "", errGeneration
	}
	payload, _ := json.Marshal(map[string]any{"model": grant.Model, "prompt": a.Prompt, "n": 1, "size": a.Size, "output_format": a.Format, "quality": "low"})
	data, err := t.generation.request(ctx, key, payload)
	if err != nil {
		return "", err
	}
	cfg, kind, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || kind != a.Format || fmt.Sprintf("%dx%d", cfg.Width, cfg.Height) != a.Size ||
		!validUpload(ctx, policy, "photo", "."+a.Format, data) {
		return "", errGenerationFailed
	}
	// Check the complete stream before exposing the file to the delivery tools.
	if _, _, err = image.Decode(bytes.NewReader(data)); err != nil {
		return "", errGenerationFailed
	}
	if !t.imageGenerationAllowed() || grant != t.runtime.Config.ImageGeneration {
		return "", errGeneration
	}
	path, err := t.saveGenerated(ctx, "image", a.Format, data)
	if err != nil {
		return "", err
	}
	return taskJSON(map[string]any{"path": path, "format": kind, "width": cfg.Width, "height": cfg.Height, "bytes": len(data), "ai_generated": true, "delivered": false})
}

func (g *imageGenerationState) request(ctx context.Context, key string, payload []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/images/generations", bytes.NewReader(payload))
	if err != nil {
		return nil, errGeneration
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	tr := g.transport
	if tr == nil {
		tr = &http.Transport{DialContext: localtools.DialPublicHTTPS, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 16 << 10}
	}
	// RoundTrip never follows redirects. Neither errors nor provider-supplied
	// URLs or revised prompts are passed back to the model.
	res, err := tr.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errGenerationFailed
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		return nil, errImageQuota
	}
	media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if res.StatusCode != 200 || media != "application/json" || res.ContentLength > maxImageResponse {
		return nil, errGenerationFailed
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxImageResponse+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || len(data) > maxImageResponse {
		return nil, errGenerationFailed
	}
	var result struct {
		Data []struct {
			Image []byte `json:"b64_json"`
		}
	}
	if json.Unmarshal(data, &result) != nil || len(result.Data) != 1 || len(result.Data[0].Image) == 0 || len(result.Data[0].Image) > telegram.MaxPhotoBytes {
		return nil, errGenerationFailed
	}
	return result.Data[0].Image, nil
}
