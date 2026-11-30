package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBehaviorInventoryComplete guards the #109 inventory handoff.
// It ensures docs/behavior-inventory.md names every go-list package and
// freezes the six source-context baselines, so #110-#123 can rely on the
// same starting points without re-deriving them.
func TestBehaviorInventoryComplete(t *testing.T) {
	repo := filepath.Join("..", "..")
	invPath := filepath.Join(repo, "docs", "behavior-inventory.md")
	scriptPath := filepath.Join(repo, "scripts", "measure-source-context.py")

	inv, err := os.ReadFile(invPath)
	if err != nil {
		t.Fatalf("read inventory: %v", err)
	}
	text := strings.ReplaceAll(string(inv), ",", "")

	packages := []string{
		"cmd/learning-review",
		"cmd/q-agent",
		"internal/agent",
		"internal/chatgptoauth",
		"internal/config",
		"internal/console",
		"internal/host",
		"internal/learning",
		"internal/llm",
		"internal/localtools",
		"internal/logging",
		"internal/maintenance",
		"internal/mcpclient",
		"internal/platform",
		"internal/process",
		"internal/redaction",
		"internal/runtime",
		"internal/sandbox",
		"internal/service",
		"internal/state",
		"internal/telegram",
		"internal/trust",
		"internal/update",
		"internal/workspace",
	}
	for _, pkg := range packages {
		if !strings.Contains(text, pkg) {
			t.Errorf("inventory missing package %q", pkg)
		}
	}

	frozen := []string{"18515", "11904", "14160", "14015", "15456", "9035"}
	for _, want := range frozen {
		if !strings.Contains(text, want) {
			t.Errorf("inventory missing frozen baseline %q", want)
		}
	}

	anchors := []string{
		"TestScheduleMonthlyYearlyOccurrences",
		"TestStructuredDistillMerges",
		"TestMCPValidServers",
		"TestRefreshAndSaveWithStaleReusesFresh",
		"TestOptionOrderingHelpAndLiteralValues",
		"TestAuthorizationAndDuplicates",
	}
	for _, anchor := range anchors {
		if !strings.Contains(text, anchor) {
			t.Errorf("inventory missing test anchor %q", anchor)
		}
	}

	if _, err := os.Stat(scriptPath); err != nil {
		t.Errorf("measurement script missing: %v", err)
	}
}
