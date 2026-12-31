package localtools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"q-agent/internal/redaction"
)

const maxDocSize = 16 << 20

var badDoc = errors.New("malformed or unsupported document")
var docLimit = errors.New("document exceeds processing limits")

type docArgs struct {
	Path   string `json:"path"`
	Page   *int   `json:"page"`
	Sheet  string `json:"sheet"`
	Range  string `json:"range"`
	Offset int    `json:"offset"`
}
type docPart struct {
	Location string `json:"location"`
	Text     string `json:"text"`
}
type docResult struct {
	Path              string    `json:"path"`
	Sheets            []string  `json:"sheets,omitempty"`
	MoreSheets        bool      `json:"more_sheets,omitempty"`
	Sheet             string    `json:"sheet,omitempty"`
	Page              int       `json:"page,omitempty"`
	Pages             int       `json:"pages,omitempty"`
	Parts             []docPart `json:"parts"`
	Truncated         bool      `json:"truncated"`
	NextOffset        int       `json:"next_offset,omitempty"`
	NextPage          int       `json:"next_page,omitempty"`
	skip, count, size int
}

// Offset counts deterministic UTF-8 chunks, so even a single very long
// paragraph can be resumed without cutting a JSON field in half.
func (d *docResult) add(loc, text string) {
	if d.Truncated || text == "" {
		return
	}
	for len(text) > 0 {
		n := min(len(text), 2048)
		for n < len(text) && !utf8.RuneStart(text[n]) {
			n--
		}
		part := docPart{loc, text[:n]}
		encoded, _ := json.Marshal(part)
		for len(encoded) > 3500 {
			n /= 2
			for !utf8.RuneStart(text[n]) {
				n--
			}
			part.Text = text[:n]
			encoded, _ = json.Marshal(part)
		}
		text = text[n:]
		if d.count >= d.skip {
			if d.size+len(encoded)+1 > 5000 {
				d.Truncated = true
				d.NextOffset = d.count
				return
			}
			d.Parts = append(d.Parts, part)
			d.size += len(encoded) + 1
		}
		d.count++
	}
}

func readDocument(ctx context.Context, dir string, raw []byte) (string, error) {
	var a docArgs
	if len(raw) > 4096 || workspaceArgs(raw, &a) != nil || a.Offset < 0 || !fs.ValidPath(a.Path) || len(a.Path) > 512 || strings.ContainsAny(a.Path, "\\\x00") || strings.HasPrefix(a.Path, ".") || strings.Contains(a.Path, "/.") {
		return "", errors.New("invalid document arguments or path")
	}
	ext := strings.ToLower(path.Ext(a.Path))
	if ext != ".pdf" && ext != ".xlsx" && ext != ".docx" || ext != ".pdf" && a.Page != nil || ext != ".xlsx" && (a.Sheet != "" || a.Range != "") {
		return "", errors.New("expected PDF with page, DOCX, or XLSX with sheet and range")
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	root, err := os.Open(dir)
	if err != nil {
		return "", errors.New("workspace unavailable")
	}
	defer root.Close()
	f, err := openTarget(root, a.Path, os.O_RDONLY)
	if err != nil {
		return "", errors.New("expected a readable regular workspace document without links")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() > maxDocSize {
		return "", docLimit
	}
	data, err := io.ReadAll(io.LimitReader(f, maxDocSize+1))
	if err != nil || len(data) == 0 || int64(len(data)) != st.Size() {
		return "", badDoc
	}
	d := docResult{Path: a.Path, Parts: []docPart{}, skip: a.Offset}
	if ext == ".pdf" {
		err = d.pdf(ctx, a, data)
	} else {
		err = d.office(ctx, a, data, ext)
	}
	if parent.Err() != nil {
		return "", parent.Err()
	}
	if ctx.Err() != nil {
		return "", errors.New("document extraction timed out")
	}
	if err != nil {
		return "", err
	}
	if a.Offset > 0 && len(d.Parts) == 0 {
		return "", errors.New("offset outside document selection")
	}
	out, err := json.Marshal(d)
	if err != nil || len(out) > OutputLimit {
		return "", docLimit
	}
	return string(out), nil
}

// Fixed binaries, no workspace filenames, shell, inherited credentials or
// writable output files. Run in the same execution boundary as other tools.
func pdfCommand(ctx context.Context, data []byte, program string, args ...string) (string, error) {
	for _, bin := range []string{"/usr/bin/prlimit", program} {
		if _, err := os.Stat(bin); err != nil {
			return "", errors.New("PDF reading requires poppler-utils and util-linux in this execution environment")
		}
	}
	flags := []string{"--as=268435456", "--cpu=5", "--", program}
	cmd := exec.CommandContext(ctx, "/usr/bin/prlimit", append(flags, args...)...)
	cmd.Dir = "/"
	cmd.Env = []string{"LC_ALL=C", "HOME=/nonexistent"}
	cmd.Stdin = bytes.NewReader(data)
	stdout, stderr := &Buffer{Max: 1 << 20}, &Buffer{Max: 1024}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		if strings.Contains(strings.ToLower(stderr.String()), "password") {
			return "", errors.New("encrypted PDF is unsupported")
		}
		return "", errors.New("PDF is damaged or exceeded extraction limits")
	}
	if stdout.Len() > 1<<20 {
		return "", docLimit
	}
	return stdout.String(), nil
}

func (d *docResult) pdf(ctx context.Context, a docArgs, data []byte) error {
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return badDoc
	}
	d.Page = 1
	if a.Page != nil {
		d.Page = *a.Page
	}
	info, err := pdfCommand(ctx, data, "/usr/bin/pdfinfo", "-")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(info, "\n") {
		if s, ok := strings.CutPrefix(line, "Pages:"); ok {
			d.Pages, _ = strconv.Atoi(strings.TrimSpace(s))
		}
		if s, ok := strings.CutPrefix(line, "Encrypted:"); ok && strings.TrimSpace(s) != "no" {
			return errors.New("encrypted PDF is unsupported")
		}
	}
	if d.Page < 1 || d.Page > d.Pages {
		return fmt.Errorf("page outside PDF (1-%d)", d.Pages)
	}
	page := strconv.Itoa(d.Page)
	text, err := pdfCommand(ctx, data, "/usr/bin/pdftotext", "-f", page, "-l", page, "-enc", "UTF-8", "-nopgbrk", "-", "-")
	if err != nil {
		return err
	}
	if !utf8.ValidString(text) {
		return badDoc
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("no extractable text on PDF page (blank or scanned); OCR unavailable")
	}
	d.add("page "+page, redactDoc(text))
	if !d.Truncated && d.Page < d.Pages {
		d.NextPage = d.Page + 1
	}
	return nil
}

func redactDoc(text string) string {
	var p *redaction.Policy
	return p.Redact(text)
}
