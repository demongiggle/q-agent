package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestBehaviorInventoryComplete(t *testing.T) {
	repo := filepath.Join("..", "..")
	invPath := filepath.Join(repo, "docs", "behavior-inventory.md")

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
		if !slices.Contains(strings.Fields(enumBlock), "q-agent/"+pkg) {
			t.Errorf("§1 enumeration missing package %q", pkg)
		}
	}

	_, sections, ok := strings.Cut(text, "## 2. Package flow inventory")
	if !ok {
		t.Fatal("package flow inventory section missing")
	}
	flows, baselines, ok := strings.Cut(sections, "## 3. Six frozen baselines")
	if !ok {
		t.Fatal("frozen baselines section missing")
	}
	for _, pkg := range packages {
		if !strings.Contains(flows, "| `"+pkg+"`") {
			t.Errorf("package flow inventory missing row for %q", pkg)
		}
	}

	baselines, _, _ = strings.Cut(baselines, "## 4.")
	for _, number := range []string{"1", "2", "3", "4", "5", "6"} {
		_, row, ok := strings.Cut(baselines, "\n| "+number+" |")
		if !ok {
			t.Errorf("missing baseline question %s", number)
			continue
		}
		line, _, _ := strings.Cut(row, "\n")
		cells := strings.Split(line, "|")
		if len(cells) < 5 || !inventoryTestReference.MatchString(cells[3]) {
			t.Errorf("baseline question %s needs a file::TestName anchor", number)
		}
	}

	for i, line := range strings.Split(text, "\n") {
		for _, ref := range inventoryTestReference.FindAllStringSubmatch(line, -1) {
			file := ref[1]
			if !strings.Contains(file, "/") {
				if !strings.HasPrefix(line, "| `") {
					t.Errorf("inventory line %d: use a repository-relative path for %s", i+1, ref[0])
					continue
				}
				pkg, _, _ := strings.Cut(strings.TrimPrefix(line, "| `"), "`")
				file = filepath.Join(pkg, file)
			}
			if err := checkInventoryTestReference(filepath.Join(repo, file), ref[2]); err != nil {
				t.Errorf("inventory line %d: %v", i+1, err)
			}
		}
	}
}

var inventoryTestReference = regexp.MustCompile(`\x60([a-zA-Z0-9_./-]+_test\.go)::(Test[a-zA-Z0-9_]+)\x60`)

func checkInventoryTestReference(path, name string) error {
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	for _, declaration := range file.Decls {
		if fn, ok := declaration.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == name {
			return nil
		}
	}
	return fmt.Errorf("%s does not declare %s", path, name)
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
