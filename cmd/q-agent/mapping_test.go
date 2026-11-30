package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBehaviorInventoryComplete checks the #109 inventory handoff.
//
// The frozen baselines live in docs/behavior-inventory.md (exact §3 rows)
// and scripts/measure-source-context.py (BASELINE_PAIRS). This test does not
// recount tokens; it guards against drift by asserting the doc contains the
// exact frozen rows, the §1 enumeration and §2 table cover every go-list
// package, and the script defines the same pairs.
func TestBehaviorInventoryComplete(t *testing.T) {
	repo := filepath.Join("..", "..")
	invPath := filepath.Join(repo, "docs", "behavior-inventory.md")
	scriptPath := filepath.Join(repo, "scripts", "measure-source-context.py")

	invBytes, err := os.ReadFile(invPath)
	if err != nil {
		t.Fatalf("read inventory: %v", err)
	}
	text := string(invBytes)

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

	// §1 is the first fenced go-list block; it must enumerate every package.
	enumBlock := fencedGoListBlock(t, text)
	for _, pkg := range packages {
		if !strings.Contains(enumBlock, "q-agent/"+pkg) {
			t.Errorf("§1 enumeration missing package %q", pkg)
		}
	}

	// §2 is the per-package flow table; each package must own a table row.
	for _, pkg := range packages {
		if !strings.Contains(text, "| `"+pkg+"`") {
			t.Errorf("§2 table missing row for package %q", pkg)
		}
	}

	// Exact frozen §3 rows (formatted total + per-file split). Bare digits
	// would also match expanded totals or unrelated numbers.
	frozenRows := []string{
		"18,515 (`13159+5356`)",
		"11,904 (`10700+1204`)",
		"14,160 (`12331+1829`)",
		"14,015 (`10524+3491`)",
		"15,456 (`9473+5983`)",
		"9,035 (`6148+2887`)",
	}
	for _, want := range frozenRows {
		if !strings.Contains(text, want) {
			t.Errorf("inventory missing exact frozen row %q", want)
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

	scriptBytes, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read measurement script: %v", err)
	}
	script := string(scriptBytes)
	if !strings.Contains(script, "BASELINE_PAIRS") {
		t.Errorf("measurement script missing BASELINE_PAIRS")
	}
	if !strings.Contains(script, "EXPANDED_MANIFESTS") {
		t.Errorf("measurement script missing EXPANDED_MANIFESTS")
	}
	// The script must define the same six starting pairs as the frozen rows.
	baselineTuples := []string{
		`("internal/state/schedule.go", "internal/state/schedule_test.go", 18515)`,
		`("internal/runtime/digest.go", "internal/runtime/memory_issue34_test.go", 11904)`,
		`("internal/config/config.go", "internal/config/mcp_test.go", 14160)`,
		`("internal/chatgptoauth/oauth.go", "internal/chatgptoauth/oauth_refresh_test.go", 14015)`,
		`("internal/console/console.go", "internal/console/console_test.go", 15456)`,
		`("internal/runtime/runtime.go", "internal/runtime/runtime_test.go", 9035)`,
	}
	for _, want := range baselineTuples {
		if !strings.Contains(script, want) {
			t.Errorf("measurement script missing pair %q", want)
		}
	}
}

// fencedGoListBlock returns the first fenced block that lists go packages.
func fencedGoListBlock(t *testing.T, text string) string {
	t.Helper()
	for _, block := range strings.Split(text, "```") {
		if strings.Contains(block, "q-agent/cmd/learning-review") &&
			strings.Contains(block, "q-agent/internal/workspace") {
			return block
		}
	}
	t.Fatalf("§1 go-list fenced block not found")
	return ""
}
