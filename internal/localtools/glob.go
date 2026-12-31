package localtools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"q-agent/internal/llm"
)

const (
	GlobName              = "glob"
	maxGlobArgsBytes      = 4 << 10
	maxGlobPatternBytes   = 256
	defaultGlobMaxResults = 100
	maxGlobMaxResults     = 500
	maxGlobVisitedEntries = 50000
)

func globSchema() llm.Tool {
	return schema(
		GlobName,
		"Find regular files matching a glob pattern (supports *, ?, [abc], and recursive **). Results are sorted lexicographically and capped. Hidden files/directories are excluded unless include_hidden is true or explicitly matched by a dot segment. Symlinks are never followed and are excluded.",
		map[string]any{
			"pattern":        textField("Relative glob pattern, e.g. '**/*.go', 'src/**/*.ts', '*.md'. Must not start with '/' or contain '..'."),
			"path":           textField("Optional base directory within /workspace; defaults to /workspace."),
			"max_results":    map[string]any{"type": "integer", "minimum": 1, "maximum": maxGlobMaxResults, "description": "Maximum matches to return (default 100, max 500)."},
			"include_hidden": map[string]any{"type": "boolean", "description": "Include dotfiles and hidden directories (default false). Explicit dot segments in pattern also match hidden paths."},
		},
		"pattern",
	)
}

func decodeStrictJSON(raw json.RawMessage, maxBytes int, target any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("arguments must be a JSON object")
	}
	if maxBytes > 0 && len(trimmed) > maxBytes {
		return fmt.Errorf("arguments exceed size limit")
	}
	d := json.NewDecoder(bytes.NewReader(trimmed))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("arguments must be a single JSON object")
	}
	return nil
}

// resolveWorkspaceRel maps a user-supplied path into a clean slash-separated
// relative path beneath workingDir. It rejects NUL bytes, backslashes, any ".."
// segment, and absolute paths outside workingDir.
func resolveWorkspaceRel(workingDir, raw string, allowRoot bool) (string, error) {
	if raw == "" {
		if allowRoot {
			return ".", nil
		}
		return "", fmt.Errorf("path is required")
	}
	if strings.ContainsAny(raw, "\x00\\") {
		return "", fmt.Errorf("invalid path")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("path escapes workspace")
		}
	}
	var rel string
	if filepath.IsAbs(raw) {
		cleanRoot := filepath.Clean(workingDir)
		cleanTarget := filepath.Clean(raw)
		r, err := filepath.Rel(cleanRoot, cleanTarget)
		if err != nil || r == ".." || strings.HasPrefix(r, "../") || filepath.IsAbs(r) {
			if evalRoot, evalErr := filepath.EvalSymlinks(cleanRoot); evalErr == nil && evalRoot != cleanRoot {
				r2, err2 := filepath.Rel(evalRoot, cleanTarget)
				if err2 != nil || r2 == ".." || strings.HasPrefix(r2, "../") || filepath.IsAbs(r2) {
					return "", fmt.Errorf("path escapes workspace")
				}
				r = r2
			} else {
				return "", fmt.Errorf("path escapes workspace")
			}
		}
		rel = filepath.ToSlash(r)
	} else {
		rel = path.Clean(raw)
	}
	if rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "", fmt.Errorf("path escapes workspace")
	}
	if rel == "." && !allowRoot {
		return "", fmt.Errorf("path must refer to a file inside workspace")
	}
	return rel, nil
}

// checkNoSymlinkPath verifies that every existing path component from root down
// to rel is not a symbolic link. If requireAllExist is true, every component
// must exist; otherwise missing trailing components are allowed (and every
// existing ancestor before them must be a real directory).
func checkNoSymlinkPath(root *os.Root, rel string, requireAllExist bool) error {
	if rel == "." {
		return nil
	}
	parts := strings.Split(rel, "/")
	cur := ""
	missing := false
	for i, part := range parts {
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		st, err := root.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) && !requireAllExist {
				missing = true
				continue
			}
			return err
		}
		if missing {
			return fmt.Errorf("invalid path hierarchy")
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlinks are not allowed")
		}
		if i < len(parts)-1 && !st.IsDir() {
			return fmt.Errorf("path parent is not a directory")
		}
	}
	return nil
}

func parseGlobPattern(raw string) ([]string, error) {
	if raw == "" || len(raw) > maxGlobPatternBytes {
		return nil, fmt.Errorf("pattern must be 1-%d bytes", maxGlobPatternBytes)
	}
	if strings.ContainsAny(raw, "\x00\\") || strings.HasPrefix(raw, "/") {
		return nil, fmt.Errorf("pattern must be a relative slash-separated glob")
	}
	rawParts := strings.Split(raw, "/")
	var segs []string
	for _, seg := range rawParts {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return nil, fmt.Errorf("pattern must not contain '..'")
		}
		if seg != "**" {
			if _, err := path.Match(seg, ""); err != nil {
				return nil, fmt.Errorf("invalid glob pattern: %w", err)
			}
		}
		// Collapse consecutive "**" segments to avoid redundant backtracking.
		if seg == "**" && len(segs) > 0 && segs[len(segs)-1] == "**" {
			continue
		}
		segs = append(segs, seg)
	}
	if len(segs) == 0 {
		return nil, fmt.Errorf("pattern is empty")
	}
	return segs, nil
}

func matchGlobSegments(patSegs, pathSegs []string, includeHidden bool) bool {
	rows, cols := len(patSegs)+1, len(pathSegs)+1
	memo := make([]int8, rows*cols)
	var match func(pi, si int) bool
	match = func(pi, si int) bool {
		idx := pi*cols + si
		if memo[idx] != 0 {
			return memo[idx] == 1
		}
		ok := false
		switch {
		case pi == len(patSegs) && si == len(pathSegs):
			ok = true
		case pi == len(patSegs):
			ok = false
		case patSegs[pi] == "**":
			if match(pi+1, si) {
				ok = true
			} else if si < len(pathSegs) && (includeHidden || !strings.HasPrefix(pathSegs[si], ".")) {
				ok = match(pi, si+1)
			}
		case si < len(pathSegs):
			p, s := patSegs[pi], pathSegs[si]
			if includeHidden || !strings.HasPrefix(s, ".") || strings.HasPrefix(p, ".") {
				if matched, err := path.Match(p, s); err == nil && matched {
					ok = match(pi+1, si+1)
				}
			}
		}
		if ok {
			memo[idx] = 1
		} else {
			memo[idx] = -1
		}
		return ok
	}
	return match(0, 0)
}

// canDescendDir reports whether any file beneath dirSegs could still match
// patSegs under the hidden-segment rules, enabling early pruning of skipped
// hidden trees like .git/.
func canDescendDir(patSegs, dirSegs []string, includeHidden bool) bool {
	// Walk forward matching dirSegs against a prefix of patSegs.
	rows, cols := len(patSegs)+1, len(dirSegs)+1
	memo := make([]int8, rows*cols)
	var reach func(pi, si int) bool
	reach = func(pi, si int) bool {
		idx := pi*cols + si
		if memo[idx] != 0 {
			return memo[idx] == 1
		}
		ok := false
		if si == len(dirSegs) {
			// Still need at least one segment beneath this directory (a file).
			ok = pi < len(patSegs)
		} else if pi < len(patSegs) {
			if patSegs[pi] == "**" {
				if reach(pi+1, si) {
					ok = true
				} else if includeHidden || !strings.HasPrefix(dirSegs[si], ".") {
					ok = reach(pi, si+1)
				}
			} else {
				p, s := patSegs[pi], dirSegs[si]
				if includeHidden || !strings.HasPrefix(s, ".") || strings.HasPrefix(p, ".") {
					if matched, err := path.Match(p, s); err == nil && matched {
						ok = reach(pi+1, si+1)
					}
				}
			}
		}
		if ok {
			memo[idx] = 1
		} else {
			memo[idx] = -1
		}
		return ok
	}
	return reach(0, 0)
}

type globResult struct {
	Base      string   `json:"base"`
	Pattern   string   `json:"pattern"`
	Matches   []string `json:"matches"`
	Count     int      `json:"count"`
	Truncated bool     `json:"truncated"`
}

func executeGlob(ctx context.Context, rawArgs json.RawMessage, options Options) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Pattern       string `json:"pattern"`
		Path          string `json:"path"`
		MaxResults    *int   `json:"max_results"`
		IncludeHidden bool   `json:"include_hidden"`
	}
	if err := decodeStrictJSON(rawArgs, maxGlobArgsBytes, &args); err != nil {
		return "", err
	}
	patSegs, err := parseGlobPattern(args.Pattern)
	if err != nil {
		return "", err
	}
	maxResults := defaultGlobMaxResults
	if args.MaxResults != nil {
		if *args.MaxResults < 1 || *args.MaxResults > maxGlobMaxResults {
			return "", fmt.Errorf("max_results must be between 1 and %d", maxGlobMaxResults)
		}
		maxResults = *args.MaxResults
	}
	baseRel, err := resolveWorkspaceRel(options.WorkingDir, args.Path, true)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(options.WorkingDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := checkNoSymlinkPath(root, baseRel, true); err != nil {
		return "", err
	}
	st, err := root.Lstat(baseRel)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("path must be a directory")
	}

	var (
		matches   []string
		truncated bool
		visited   int
	)
	walkRoot := baseRel
	err = fs.WalkDir(root.FS(), walkRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			// Permission errors on the requested base fail the call;
			// unreadable subtrees beneath base fail only if fatal, otherwise report.
			return walkErr
		}
		if p == walkRoot {
			return nil
		}
		visited++
		if visited > maxGlobVisitedEntries {
			truncated = true
			return fs.SkipAll
		}
		// Never follow or emit symlinks.
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		relFromBase := p
		if walkRoot != "." {
			relFromBase = strings.TrimPrefix(p, walkRoot+"/")
		}
		segs := strings.Split(relFromBase, "/")
		if d.IsDir() {
			if !canDescendDir(patSegs, segs, args.IncludeHidden) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if !matchGlobSegments(patSegs, segs, args.IncludeHidden) {
			return nil
		}
		if len(matches) >= maxResults {
			truncated = true
			return fs.SkipAll
		}
		matches = append(matches, p)
		return nil
	})
	if err != nil {
		return "", err
	}
	slices.Sort(matches)
	if matches == nil {
		matches = []string{}
	}
	return marshalBoundedGlob(globResult{
		Base:      baseRel,
		Pattern:   args.Pattern,
		Matches:   matches,
		Count:     len(matches),
		Truncated: truncated,
	})
}

func marshalBoundedGlob(res globResult) (string, error) {
	for {
		res.Count = len(res.Matches)
		raw, err := json.Marshal(res)
		if err != nil {
			return "", err
		}
		if len(raw) <= OutputLimit || len(res.Matches) == 0 {
			return string(raw), nil
		}
		// Trim matches until the serialized JSON fits cleanly within OutputLimit.
		drop := max(1, len(res.Matches)/4)
		res.Matches = res.Matches[:len(res.Matches)-drop]
		res.Truncated = true
	}
}
