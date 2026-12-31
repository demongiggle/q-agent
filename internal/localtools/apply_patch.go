package localtools

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"q-agent/internal/llm"
)

const (
	ApplyPatchName       = "apply_patch"
	maxPatchArgsBytes    = 512 << 10
	maxPatchFiles        = 20
	maxPatchEditsPerFile = 50
	maxPatchFileBytes    = 8 << 20
)

// Test hook used solely within package localtools to inject deterministic
// concurrent filesystem mutations at commit boundaries. Always nil in production.
var (
	applyPatchBeforeCommit func()
	applyPatchAfterFile    func(index int, relPath string)
)

type patchLockEntry struct {
	mu   sync.Mutex
	refs int
}

var (
	patchLocksMu sync.Mutex
	patchLocks   = map[string]*patchLockEntry{}
)

// lockWorkspaceCommit serializes the verify-and-commit critical section per
// workspace so concurrent apply_patch calls on the same directory cannot
// silently overwrite each other between verification and rename.
func lockWorkspaceCommit(workingDir string) func() {
	key := filepath.Clean(workingDir)
	if resolved, err := filepath.EvalSymlinks(key); err == nil {
		key = resolved
	}
	patchLocksMu.Lock()
	entry := patchLocks[key]
	if entry == nil {
		entry = &patchLockEntry{}
		patchLocks[key] = entry
	}
	entry.refs++
	patchLocksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		patchLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(patchLocks, key)
		}
		patchLocksMu.Unlock()
	}
}

func applyPatchSchema() llm.Tool {
	return schema(
		ApplyPatchName,
		"Validate and apply an atomic multi-file patch inside the workspace (update, create, or delete text files). Pre-validates all paths, binary/UTF-8 safety, and old_text matches before writing. On conflict or concurrent modification, avoids partial writes, rolls back committed files where possible, and reports per-file status and actual changed_files.",
		map[string]any{
			"files": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    maxPatchFiles,
				"description": "Ordered list of unique workspace file operations to apply together.",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"path", "action"},
					"properties": map[string]any{
						"path":   textField("Workspace-relative path (or absolute path inside the workspace). Must not traverse '..' or target symlinks."),
						"action": map[string]any{"type": "string", "enum": []string{"update", "create", "delete"}, "description": "Operation to perform on this file."},
						"edits": map[string]any{
							"type":        "array",
							"minItems":    1,
							"maxItems":    maxPatchEditsPerFile,
							"description": "Required for action='update': sequential exact replacements applied in order. Pure-CRLF files preserve CRLF when given LF edits.",
							"items": map[string]any{
								"type":                 "object",
								"additionalProperties": false,
								"required":             []string{"old_text", "new_text"},
								"properties": map[string]any{
									"old_text": textField("Nonempty unique text span to replace."),
									"new_text": textField("Replacement text."),
								},
							},
						},
						"content": textField("Required for action='create': complete UTF-8 text content of the new file."),
					},
				},
			},
		},
		"files",
	)
}

type patchEdit struct {
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

type patchFileSpec struct {
	Path    string      `json:"path"`
	Action  string      `json:"action"`
	Edits   []patchEdit `json:"edits"`
	Content *string     `json:"content"`
}

type patchFileResult struct {
	Path         string `json:"path"`
	Action       string `json:"action"`
	Status       string `json:"status"`
	EditsApplied int    `json:"edits_applied,omitempty"`
	Changed      bool   `json:"changed"`
	Error        string `json:"error,omitempty"`
}

type patchReport struct {
	Applied      bool              `json:"applied"`
	RolledBack   bool              `json:"rolled_back,omitempty"`
	ChangedFiles []string          `json:"changed_files"`
	Results      []patchFileResult `json:"results"`
}

type plannedPatch struct {
	index        int
	relPath      string
	action       string
	origBytes    []byte
	origHash     [32]byte
	origMode     fs.FileMode
	newBytes     []byte
	editsApplied int
	tmpRel       string
	createdDirs  []string
}

func isTextUTF8(data []byte) bool {
	return bytes.IndexByte(data, 0) < 0 && utf8.Valid(data)
}

func applySingleEdit(content, oldText, newText string) (string, error) {
	if oldText == "" {
		return "", fmt.Errorf("old_text must be nonempty")
	}
	if n := strings.Count(content, oldText); n == 1 {
		return strings.Replace(content, oldText, newText, 1), nil
	} else if n > 1 {
		return "", fmt.Errorf("old_text matched %d times; must match exactly once", n)
	}
	// If the file uses pure CRLF and the caller sent LF-only text, adapt the
	// edit to CRLF so existing line endings are preserved.
	hasCRLF := strings.Contains(content, "\r\n")
	pureCRLF := hasCRLF && !strings.Contains(strings.ReplaceAll(content, "\r\n", ""), "\n")
	if pureCRLF && !strings.Contains(oldText, "\r") && strings.Contains(oldText, "\n") && !strings.Contains(newText, "\r") {
		crlfOld := strings.ReplaceAll(oldText, "\n", "\r\n")
		crlfNew := strings.ReplaceAll(newText, "\n", "\r\n")
		if n := strings.Count(content, crlfOld); n == 1 {
			return strings.Replace(content, crlfOld, crlfNew, 1), nil
		} else if n > 1 {
			return "", fmt.Errorf("old_text matched %d times (CRLF); must match exactly once", n)
		}
	}
	normContent := strings.ReplaceAll(content, "\r\n", "\n")
	normOld := strings.ReplaceAll(oldText, "\r\n", "\n")
	if normOld != "" && strings.Contains(normContent, normOld) {
		return "", fmt.Errorf("old_text not found (line ending mismatch)")
	}
	return "", fmt.Errorf("old_text not found")
}

func readBoundedRegular(root *os.Root, rel string, checkWritable bool) ([]byte, fs.FileMode, error) {
	if err := checkNoSymlinkPath(root, rel, true); err != nil {
		return nil, 0, err
	}
	st, err := root.Lstat(rel)
	if err != nil {
		return nil, 0, err
	}
	if !st.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("target must be a regular file")
	}
	if st.Size() > maxPatchFileBytes {
		return nil, 0, fmt.Errorf("file exceeds %d byte patch limit", maxPatchFileBytes)
	}
	flag := os.O_RDONLY
	if checkWritable {
		flag = os.O_RDWR
	}
	f, err := root.OpenFile(rel, flag, 0)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	fst, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !fst.Mode().IsRegular() || !os.SameFile(st, fst) {
		return nil, 0, fmt.Errorf("target changed during open")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPatchFileBytes+1))
	if err != nil {
		return nil, 0, err
	}
	if len(data) > maxPatchFileBytes {
		return nil, 0, fmt.Errorf("file exceeds %d byte patch limit", maxPatchFileBytes)
	}
	return data, st.Mode().Perm(), nil
}

func stageTempFile(root *os.Root, targetRel string, data []byte, mode fs.FileMode) (string, error) {
	dir := path.Dir(targetRel)
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	name := ".q-agent-patch-" + hex.EncodeToString(suffix[:]) + ".tmp"
	tmpRel := name
	if dir != "." {
		tmpRel = dir + "/" + name
	}
	f, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return "", err
	}
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil {
		_ = root.Remove(tmpRel)
		return "", writeErr
	}
	if syncErr != nil {
		_ = root.Remove(tmpRel)
		return "", syncErr
	}
	if closeErr != nil {
		_ = root.Remove(tmpRel)
		return "", closeErr
	}
	return tmpRel, nil
}

func ensureParentDirs(root *os.Root, targetRel string) ([]string, error) {
	dir := path.Dir(targetRel)
	if dir == "." {
		return nil, nil
	}
	parts := strings.Split(dir, "/")
	var created []string
	cur := ""
	for _, part := range parts {
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		st, err := root.Lstat(cur)
		if err == nil {
			if st.Mode()&os.ModeSymlink != 0 {
				return created, fmt.Errorf("symlinks are not allowed")
			}
			if !st.IsDir() {
				return created, fmt.Errorf("path parent is not a directory")
			}
			continue
		}
		if !os.IsNotExist(err) {
			return created, err
		}
		if err := root.Mkdir(cur, 0755); err != nil {
			return created, err
		}
		created = append(created, cur)
	}
	return created, nil
}

func cleanupEmptyDirs(root *os.Root, dirs []string) {
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = root.Remove(dirs[i])
	}
}

func verifyUnchanged(root *os.Root, plan *plannedPatch) error {
	switch plan.action {
	case "create":
		if err := checkNoSymlinkPath(root, plan.relPath, false); err != nil {
			return err
		}
		if _, err := root.Lstat(plan.relPath); err == nil {
			return fmt.Errorf("file changed concurrently during patch (created externally)")
		} else if !os.IsNotExist(err) {
			return err
		}
		return nil
	case "update", "delete":
		data, _, err := readBoundedRegular(root, plan.relPath, plan.action == "update")
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("file changed concurrently during patch (removed externally)")
			}
			return err
		}
		if sha256.Sum256(data) != plan.origHash {
			return fmt.Errorf("file changed concurrently during patch")
		}
		return nil
	default:
		return fmt.Errorf("unsupported action %q", plan.action)
	}
}

func createExclusiveFromStage(root *os.Root, tmpRel, targetRel string, data []byte, mode fs.FileMode) error {
	if err := root.Link(tmpRel, targetRel); err == nil {
		_ = root.Remove(tmpRel)
		return nil
	} else if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("file changed concurrently during patch (created externally)")
	} else if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EXDEV) && !errors.Is(err, syscall.ENOTSUP) && !errors.Is(err, syscall.EOPNOTSUPP) {
		return err
	}
	// Fallback when hard links are unsupported by the underlying filesystem.
	f, err := root.OpenFile(targetRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("file changed concurrently during patch (created externally)")
		}
		return err
	}
	_, wErr := f.Write(data)
	sErr := f.Sync()
	cErr := f.Close()
	if wErr != nil {
		_ = root.Remove(targetRel)
		return wErr
	}
	if sErr != nil {
		_ = root.Remove(targetRel)
		return sErr
	}
	if cErr != nil {
		_ = root.Remove(targetRel)
		return cErr
	}
	_ = root.Remove(tmpRel)
	return nil
}

func rollbackPlan(root *os.Root, plan *plannedPatch) error {
	switch plan.action {
	case "create":
		if err := root.Remove(plan.relPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		cleanupEmptyDirs(root, plan.createdDirs)
		return nil
	case "update", "delete":
		tmpRel, err := stageTempFile(root, plan.relPath, plan.origBytes, plan.origMode)
		if err != nil {
			return err
		}
		if err := root.Rename(tmpRel, plan.relPath); err != nil {
			_ = root.Remove(tmpRel)
			return err
		}
		return nil
	default:
		return fmt.Errorf("unsupported rollback action %q", plan.action)
	}
}

func formatPatchReport(rep patchReport) string {
	if rep.ChangedFiles == nil {
		rep.ChangedFiles = []string{}
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		return ""
	}
	return Limit(string(raw))
}

func executeApplyPatch(ctx context.Context, rawArgs json.RawMessage, options Options) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Files []patchFileSpec `json:"files"`
	}
	if err := decodeStrictJSON(rawArgs, maxPatchArgsBytes, &args); err != nil {
		return "", err
	}
	if len(args.Files) == 0 || len(args.Files) > maxPatchFiles {
		return "", fmt.Errorf("files must contain between 1 and %d operations", maxPatchFiles)
	}
	root, err := os.OpenRoot(options.WorkingDir)
	if err != nil {
		return "", err
	}
	defer root.Close()

	// Phase 1: Validate every operation and compute all target bytes in memory
	// without modifying the filesystem.
	results := make([]patchFileResult, len(args.Files))
	plans := make([]*plannedPatch, len(args.Files))
	seen := make(map[string]bool, len(args.Files))
	var firstErr error
	var firstErrPath string

	recordPreflightErr := func(i int, displayPath, action, status string, err error) {
		results[i] = patchFileResult{
			Path:    displayPath,
			Action:  action,
			Status:  status,
			Changed: false,
			Error:   err.Error(),
		}
		if firstErr == nil {
			firstErr = err
			firstErrPath = displayPath
		}
	}

	for i, spec := range args.Files {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		rel, err := resolveWorkspaceRel(options.WorkingDir, spec.Path, false)
		if err != nil {
			recordPreflightErr(i, spec.Path, spec.Action, "invalid", err)
			continue
		}
		if seen[rel] {
			recordPreflightErr(i, rel, spec.Action, "conflict", fmt.Errorf("duplicate path in patch; combine edits for the same file"))
			continue
		}
		seen[rel] = true

		switch spec.Action {
		case "update":
			if spec.Content != nil {
				recordPreflightErr(i, rel, spec.Action, "invalid", fmt.Errorf("content is not allowed for action 'update'"))
				continue
			}
			if len(spec.Edits) == 0 || len(spec.Edits) > maxPatchEditsPerFile {
				recordPreflightErr(i, rel, spec.Action, "invalid", fmt.Errorf("edits must contain between 1 and %d items", maxPatchEditsPerFile))
				continue
			}
			data, mode, err := readBoundedRegular(root, rel, true)
			if err != nil {
				recordPreflightErr(i, rel, spec.Action, "conflict", err)
				continue
			}
			if !isTextUTF8(data) {
				recordPreflightErr(i, rel, spec.Action, "conflict", fmt.Errorf("binary or non-UTF-8 file cannot be patched"))
				continue
			}
			updated := string(data)
			var editErr error
			for idx, edit := range spec.Edits {
				if !isTextUTF8([]byte(edit.OldText)) || !isTextUTF8([]byte(edit.NewText)) {
					editErr = fmt.Errorf("edit %d contains binary or invalid UTF-8 text", idx+1)
					break
				}
				next, e := applySingleEdit(updated, edit.OldText, edit.NewText)
				if e != nil {
					editErr = fmt.Errorf("edit %d: %w", idx+1, e)
					break
				}
				updated = next
			}
			if editErr != nil {
				recordPreflightErr(i, rel, spec.Action, "conflict", editErr)
				continue
			}
			if len(updated) > maxPatchFileBytes {
				recordPreflightErr(i, rel, spec.Action, "conflict", fmt.Errorf("patched file exceeds %d byte limit", maxPatchFileBytes))
				continue
			}
			plans[i] = &plannedPatch{
				index:        i,
				relPath:      rel,
				action:       "update",
				origBytes:    data,
				origHash:     sha256.Sum256(data),
				origMode:     mode,
				newBytes:     []byte(updated),
				editsApplied: len(spec.Edits),
			}
			results[i] = patchFileResult{Path: rel, Action: "update", Status: "validated", EditsApplied: len(spec.Edits)}

		case "create":
			if len(spec.Edits) > 0 {
				recordPreflightErr(i, rel, spec.Action, "invalid", fmt.Errorf("edits are not allowed for action 'create'"))
				continue
			}
			if spec.Content == nil {
				recordPreflightErr(i, rel, spec.Action, "invalid", fmt.Errorf("content is required for action 'create'"))
				continue
			}
			if len(*spec.Content) > maxPatchFileBytes {
				recordPreflightErr(i, rel, spec.Action, "invalid", fmt.Errorf("content exceeds %d byte limit", maxPatchFileBytes))
				continue
			}
			if !isTextUTF8([]byte(*spec.Content)) {
				recordPreflightErr(i, rel, spec.Action, "invalid", fmt.Errorf("binary or non-UTF-8 content cannot be created"))
				continue
			}
			if err := checkNoSymlinkPath(root, rel, false); err != nil {
				recordPreflightErr(i, rel, spec.Action, "conflict", err)
				continue
			}
			if _, err := root.Lstat(rel); err == nil {
				recordPreflightErr(i, rel, spec.Action, "conflict", fmt.Errorf("file already exists"))
				continue
			} else if !os.IsNotExist(err) {
				recordPreflightErr(i, rel, spec.Action, "conflict", err)
				continue
			}
			plans[i] = &plannedPatch{
				index:    i,
				relPath:  rel,
				action:   "create",
				origMode: 0644,
				newBytes: []byte(*spec.Content),
			}
			results[i] = patchFileResult{Path: rel, Action: "create", Status: "validated"}

		case "delete":
			if spec.Content != nil || len(spec.Edits) > 0 {
				recordPreflightErr(i, rel, spec.Action, "invalid", fmt.Errorf("content and edits are not allowed for action 'delete'"))
				continue
			}
			data, mode, err := readBoundedRegular(root, rel, false)
			if err != nil {
				recordPreflightErr(i, rel, spec.Action, "conflict", err)
				continue
			}
			plans[i] = &plannedPatch{
				index:     i,
				relPath:   rel,
				action:    "delete",
				origBytes: data,
				origHash:  sha256.Sum256(data),
				origMode:  mode,
			}
			results[i] = patchFileResult{Path: rel, Action: "delete", Status: "validated"}

		default:
			recordPreflightErr(i, rel, spec.Action, "invalid", fmt.Errorf("action must be update, create, or delete"))
		}
	}

	if firstErr != nil {
		report := patchReport{Applied: false, ChangedFiles: []string{}, Results: results}
		return formatPatchReport(report), fmt.Errorf("apply_patch validation failed on %s (no files modified): %w", firstErrPath, firstErr)
	}

	// Phase 2a: Stage temp files (and create missing parent directories for
	// creates) before modifying any real target file.
	cleanupStaged := func() {
		for i := len(plans) - 1; i >= 0; i-- {
			p := plans[i]
			if p == nil {
				continue
			}
			if p.tmpRel != "" {
				_ = root.Remove(p.tmpRel)
				p.tmpRel = ""
			}
			if len(p.createdDirs) > 0 && !results[i].Changed {
				cleanupEmptyDirs(root, p.createdDirs)
				p.createdDirs = nil
			}
		}
	}
	defer cleanupStaged()

	for i, p := range plans {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if p.action == "create" {
			dirs, err := ensureParentDirs(root, p.relPath)
			p.createdDirs = dirs
			if err != nil {
				results[i].Status = "error"
				results[i].Error = err.Error()
				report := patchReport{Applied: false, ChangedFiles: []string{}, Results: results}
				return formatPatchReport(report), fmt.Errorf("apply_patch staging failed on %s (no files modified): %w", p.relPath, err)
			}
		}
		if p.action == "update" || p.action == "create" {
			tmpRel, err := stageTempFile(root, p.relPath, p.newBytes, p.origMode)
			if err != nil {
				results[i].Status = "error"
				results[i].Error = err.Error()
				report := patchReport{Applied: false, ChangedFiles: []string{}, Results: results}
				return formatPatchReport(report), fmt.Errorf("apply_patch staging failed on %s (no files modified): %w", p.relPath, err)
			}
			p.tmpRel = tmpRel
		}
	}

	if applyPatchBeforeCommit != nil {
		applyPatchBeforeCommit()
	}

	unlockCommit := lockWorkspaceCommit(options.WorkingDir)
	defer unlockCommit()

	// Phase 2b: Re-verify every target immediately before committing so
	// concurrent modifications abort with zero disk changes.
	for i, p := range plans {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := verifyUnchanged(root, p); err != nil {
			results[i].Status = "conflict"
			results[i].Error = err.Error()
			report := patchReport{Applied: false, ChangedFiles: []string{}, Results: results}
			return formatPatchReport(report), fmt.Errorf("apply_patch aborted on %s (no files modified): %w", p.relPath, err)
		}
	}

	// Phase 2c: Commit each file with per-file re-verification and automatic
	// rollback if any later step fails.
	committed := make([]int, 0, len(plans))
	for i, p := range plans {
		if err := ctx.Err(); err != nil {
			return abortWithRollback(root, plans, results, committed, i, err)
		}
		if err := verifyUnchanged(root, p); err != nil {
			return abortWithRollback(root, plans, results, committed, i, err)
		}
		var commitErr error
		switch p.action {
		case "update":
			commitErr = root.Rename(p.tmpRel, p.relPath)
			if commitErr == nil {
				p.tmpRel = ""
			}
		case "create":
			commitErr = createExclusiveFromStage(root, p.tmpRel, p.relPath, p.newBytes, p.origMode)
			if commitErr == nil {
				p.tmpRel = ""
			}
		case "delete":
			commitErr = root.Remove(p.relPath)
		}
		if commitErr != nil {
			return abortWithRollback(root, plans, results, committed, i, commitErr)
		}
		results[i].Status = "applied"
		results[i].Changed = true
		committed = append(committed, i)
		if applyPatchAfterFile != nil {
			applyPatchAfterFile(i, p.relPath)
		}
	}

	changed := make([]string, len(plans))
	for i, p := range plans {
		changed[i] = p.relPath
	}
	report := patchReport{
		Applied:      true,
		ChangedFiles: changed,
		Results:      results,
	}
	return formatPatchReport(report), nil
}

func abortWithRollback(root *os.Root, plans []*plannedPatch, results []patchFileResult, committed []int, failedIdx int, cause error) (string, error) {
	results[failedIdx].Status = "conflict"
	results[failedIdx].Changed = false
	results[failedIdx].Error = cause.Error()
	for j := failedIdx + 1; j < len(results); j++ {
		results[j].Status = "skipped"
		results[j].Changed = false
	}
	allRolledBack := true
	var remainingChanged []string
	for k := len(committed) - 1; k >= 0; k-- {
		idx := committed[k]
		if rbErr := rollbackPlan(root, plans[idx]); rbErr != nil {
			allRolledBack = false
			results[idx].Status = "changed_rollback_failed"
			results[idx].Changed = true
			results[idx].Error = "rollback failed: " + rbErr.Error()
			remainingChanged = append(remainingChanged, plans[idx].relPath)
		} else {
			results[idx].Status = "rolled_back"
			results[idx].Changed = false
		}
	}
	// Preserve patch order in remainingChanged.
	for i, j := 0, len(remainingChanged)-1; i < j; i, j = i+1, j-1 {
		remainingChanged[i], remainingChanged[j] = remainingChanged[j], remainingChanged[i]
	}
	report := patchReport{
		Applied:      false,
		RolledBack:   allRolledBack && len(committed) > 0,
		ChangedFiles: remainingChanged,
		Results:      results,
	}
	if len(remainingChanged) > 0 {
		return formatPatchReport(report), fmt.Errorf("apply_patch failed on %s; rollback incomplete; changed files remain %v: %w", plans[failedIdx].relPath, remainingChanged, cause)
	}
	if len(committed) > 0 {
		return formatPatchReport(report), fmt.Errorf("apply_patch aborted on %s (all prior changes rolled back): %w", plans[failedIdx].relPath, cause)
	}
	return formatPatchReport(report), fmt.Errorf("apply_patch aborted on %s (no files modified): %w", plans[failedIdx].relPath, cause)
}
