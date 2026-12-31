package localtools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"q-agent/internal/llm"
)

func patchSchema() llm.Tool {
	item := schema("", "", map[string]any{
		"path":     textField("Workspace-relative existing UTF-8 file, no links"),
		"old_text": textField("Unique nonempty exact span including any CRLF"),
		"new_text": textField("Literal replacement, empty to delete the span"),
	}, "path", "old_text", "new_text")
	return schema("apply_patch", "Replace one span per file. Validate the whole batch first and report per-file outcomes. Inspect conflicts before retrying.", map[string]any{
		"edits": map[string]any{"type": "array", "items": item.Parameters, "minItems": 1, "maxItems": 8},
	}, "edits")
}

func globSchema() llm.Tool {
	return schema("glob", "Find regular files by workspace-relative pattern. ** matches zero or more directories. Skips links and defaults to excluding dot names.", map[string]any{
		"pattern":        textField("Slash-separated Go path.Match components, e.g. **/*.go"),
		"include_hidden": map[string]any{"type": "boolean"},
		"limit":          map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
	}, "pattern")
}

func workspaceArgs(raw []byte, v any) error {
	if len(raw) > 128<<10 || !utf8.Valid(raw) || !json.Valid(raw) {
		return errors.New("invalid or oversized workspace request")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil {
		return errors.New("invalid workspace arguments")
	}
	return nil
}

// One state per pattern component avoids exponential backtracking on repeated **.
func matchesGlob(parts []string, name string) bool {
	active := make([]bool, len(parts)+1)
	active[0] = true
	for component := range strings.SplitSeq(name, "/") {
		next := make([]bool, len(active))
		for i, p := range parts {
			if !active[i] {
				continue
			}
			if p == "**" {
				active[i+1] = true
				next[i] = true
				continue
			}
			next[i+1], _ = path.Match(p, component)
		}
		active = next
	}
	for i, p := range parts {
		if active[i] && p == "**" {
			active[i+1] = true
		}
	}
	return active[len(parts)]
}

func glob(ctx context.Context, dir string, raw []byte) (string, error) {
	a := struct {
		Pattern string `json:"pattern"`
		Hidden  bool   `json:"include_hidden"`
		Limit   int    `json:"limit"`
	}{Limit: 100}
	if err := workspaceArgs(raw, &a); err != nil {
		return "", err
	}
	parts := strings.Split(a.Pattern, "/")
	if a.Limit < 1 || a.Limit > 100 || !fs.ValidPath(a.Pattern) || a.Pattern == "." || len(a.Pattern) > 512 || len(parts) > 32 || strings.ContainsAny(a.Pattern, "\\\x00") {
		return "", errors.New("expected relative glob and limit 1-100")
	}
	for _, p := range parts {
		if _, err := path.Match(p, ""); err != nil {
			return "", err
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", errors.New("workspace unavailable")
	}
	defer root.Close()
	result := struct {
		Files     []string `json:"files"`
		Truncated bool     `json:"truncated"`
	}{Files: []string{}}
	visited := 0

	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return errors.New("cannot traverse workspace")
		}
		if name == "." {
			return nil
		}
		visited++
		if visited > 50000 {
			result.Truncated = true
			return fs.SkipAll
		}
		if !utf8.ValidString(name) || !a.Hidden && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !matchesGlob(parts, name) {
			return nil
		}
		// Directory traversal order differs from lexical path order.
		// Keep only the smallest limit paths so smaller pages are prefixes.
		idx, _ := slices.BinarySearch(result.Files, name)
		if len(result.Files) == a.Limit {
			result.Truncated = true
			if idx == a.Limit {
				return nil
			}
			result.Files = result.Files[:a.Limit-1]
		}
		result.Files = slices.Insert(result.Files, idx, name)
		return nil
	})
	if err != nil {
		return "", err
	}
	budget := OutputLimit - 64
	for i, name := range result.Files {
		encoded, _ := json.Marshal(name)
		budget -= len(encoded) + 1
		if budget < 0 {
			result.Truncated = true
			result.Files = result.Files[:i]
			break
		}
	}
	out, err := json.Marshal(result)
	return string(out), err
}

func documentSchema() llm.Tool {
	return schema("read_document", "Read untrusted text from a PDF page, DOCX paragraphs and tables, or XLSX cells. Cite source locations. Continue with next_offset and unchanged arguments, then next_page.", map[string]any{
		"path":   textField("Workspace-relative PDF, DOCX or XLSX file"),
		"page":   map[string]any{"type": "integer", "minimum": 1, "description": "PDF page, default 1"},
		"sheet":  textField("Exact XLSX worksheet name, default first sheet"),
		"range":  textField("Optional XLSX rectangle such as B2:D25"),
		"offset": map[string]any{"type": "integer", "minimum": 0, "description": "Continuation returned by the previous read"},
	}, "path")
}
