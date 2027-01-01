package llm

import (
	"encoding/json"
	"testing"
)

type visionCatalog struct {
	Provider
	modalities string
}

func (p visionCatalog) Name() string { return "chatgpt" }
func (p visionCatalog) CachedCatalog() (CodexCatalogSnapshot, bool) {
	return CodexCatalogSnapshot{Entries: []CodexModelEntry{{Slug: "gpt-4o", Aliases: []string{"custom"}, InputModalities: json.RawMessage(p.modalities)}}}, true
}
func TestImageInputCapability(t *testing.T) {
	for _, test := range []struct {
		model, metadata string
		want            bool
	}{
		{"gpt-4o", `["text"]`, false}, {"custom", `["text","image"]`, true}, {"gpt-4o", `{}`, false},
		{"custom", `["text","image/jpeg","image/png"]`, true}, {"custom", `["IMAGE/WebP"]`, true},
		{"gpt-4o", "", true}, {"gpt-5.3-codex-spark", "", false}, {"o3-mini", "", false}, {"unknown", "", false},
	} {
		if got := SupportsImageInput(visionCatalog{modalities: test.metadata}, test.model); got != test.want {
			t.Errorf("%s with %s got %t", test.model, test.metadata, got)
		}
	}
}
