package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

// Inspect models only when an eligible conversation is ready for research.
// Only the chat request to the selected local completion model carries text.
func (p *learningOllama) installedLearningModel(ctx context.Context) (string, error) {
	var tags struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := p.modelMetadata(ctx, "/api/tags", nil, &tags); err != nil {
		return "", err
	}
	for _, tag := range tags.Models {
		if tag.Name == "" || strings.Contains(strings.ToLower(tag.Name), "cloud") {
			continue
		}
		var info struct {
			RemoteModel  string         `json:"remote_model"`
			RemoteHost   string         `json:"remote_host"`
			ModelInfo    map[string]any `json:"model_info"`
			Capabilities []string       `json:"capabilities"`
		}
		body, err := json.Marshal(map[string]string{"model": tag.Name})
		if err != nil {
			return "", err
		}
		if err := p.modelMetadata(ctx, "/api/show", body, &info); err != nil {
			return "", err
		}
		if info.RemoteModel == "" && info.RemoteHost == "" && info.ModelInfo["general.architecture"] != nil &&
			slices.Contains(info.Capabilities, "completion") {
			return tag.Name, nil
		}
	}
	return "", fmt.Errorf("overnight learning needs an installed local Ollama completion model")
}

func (p *learningOllama) modelMetadata(ctx context.Context, path string, body []byte, out any) error {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(p.endpoint, "/api/chat")+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("inspect local Ollama models: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("local Ollama %s returned HTTP %d", path, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}
