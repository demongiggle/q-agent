package state

import (
	"strings"
	"testing"
	"time"

	"q-agent/internal/learning"
)

func TestLearningRecallMarksTruncatedSource(t *testing.T) {
	now := time.Now().UTC()
	hit := LearningRecall{
		Note: learning.Note{Title: "Public question", Summary: "Summary."},
		Sources: []learning.Source{{
			CanonicalURI: "https://example.org/document", FetchedAt: now, Truncated: true,
		}},
	}
	if text := hit.Markdown(nil, now, 2048); !strings.Contains(text, ", truncated)") {
		t.Fatalf("truncated source is not marked in recall: %q", text)
	}
}
