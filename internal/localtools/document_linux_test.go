package localtools

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"q-agent/internal/llm"
)

func officeFixture(t *testing.T, dir, name string, files map[string]string) {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	files["[Content_Types].xml"] = "<Types/>"
	for key, data := range files {
		w, err := z.Create(key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func readFixture(t *testing.T, dir, args string) docResult {
	t.Helper()
	got, err := workspaceCall(t, dir, "read_document", args)
	if err != nil || len(got) > OutputLimit {
		t.Fatal(err, len(got))
	}
	var d docResult
	if err := json.Unmarshal([]byte(got), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDocumentPDF(t *testing.T) {
	for _, bin := range []string{"pdfinfo", "pdftotext", "prlimit"} {
		if _, err := os.Stat("/usr/bin/" + bin); err != nil {
			t.Skip("missing " + bin)
		}
	}
	dir, err := filepath.Abs("testdata/documents")
	if err != nil {
		t.Fatal(err)
	}
	d := readFixture(t, dir, `{"path":"pages.pdf"}`)
	if d.Pages != 3 || d.NextPage != 2 || !strings.Contains(d.Parts[0].Text, "第一頁") {
		t.Fatal(d)
	}
	d = readFixture(t, dir, `{"path":"pages.pdf","page":2}`)
	if d.Parts[0].Location != "page 2" || !strings.Contains(d.Parts[0].Text, "Second page") {
		t.Fatal(d)
	}
	for args, want := range map[string]string{`{"path":"locked.pdf"}`: "encrypted", `{"path":"pages.pdf","page":3}`: "OCR", `{"path":"pages.pdf","page":4}`: "outside"} {
		if _, err := workspaceCall(t, dir, "read_document", args); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(args, err)
		}
	}
}

func TestDocumentWord(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("金澤旅遊。", 900)
	doc := `<w:document xmlns:w="urn:w"><w:body><w:p><w:r><w:t>` + long + `</w:t></w:r></w:p><w:tbl><w:tr><w:tc><w:p><w:r><w:t>車票</w:t></w:r><w:r><w:t>金額</w:t></w:r></w:p></w:tc></w:tr></w:tbl><w:p><w:r><w:t>api_key=privateinformation</w:t></w:r></w:p></w:body></w:document>`
	officeFixture(t, dir, "d.docx", map[string]string{"word/document.xml": doc})
	var all strings.Builder
	offset := 0
	for {
		d := readFixture(t, dir, fmt.Sprintf(`{"path":"d.docx","offset":%d}`, offset))
		for _, p := range d.Parts {
			if p.Text == "車票金額" && p.Location != "table 1 row 1 cell 1 paragraph 2" {
				t.Fatal(p)
			}
			all.WriteString(p.Text)
		}
		if !d.Truncated {
			break
		}
		if d.NextOffset <= offset {
			t.Fatal(d.NextOffset)
		}
		offset = d.NextOffset
	}
	if offset == 0 || !strings.HasPrefix(all.String(), long+"車票金額") || strings.Contains(all.String(), "privateinformation") {
		t.Fatal("invalid continuation or redaction")
	}
}

func TestDocumentSpreadsheet(t *testing.T) {
	dir := t.TempDir()
	var sheet strings.Builder
	sheet.WriteString(`<worksheet><sheetData><row><c r="A1" t="inlineStr"><is><t>不選</t></is></c><c r="B1" t="s"><v>0</v></c><c r="C1"><f>1+2</f><v>3</v></c></row>`)
	for i := 2; i <= 30000; i++ {
		fmt.Fprintf(&sheet, `<row><c r="B%d"><v>%d</v></c></row>`, i, i)
	}
	sheet.WriteString("</sheetData></worksheet>")
	files := map[string]string{
		"xl/workbook.xml":            `<workbook xmlns:r="urn:r"><sheets><sheet name="說明" r:id="r1"/><sheet name="支出" r:id="r2"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="r1" Type="test/worksheet" Target="worksheets/one.xml"/><Relationship Id="r2" Type="test/worksheet" Target="/xl/worksheets/two.xml"/></Relationships>`,
		"xl/worksheets/one.xml":      `<worksheet/>`,
		"xl/worksheets/two.xml":      sheet.String(),
		"xl/sharedStrings.xml":       `<sst><si><r><t>交通</t></r><r><t>費</t></r></si></sst>`,
	}
	officeFixture(t, dir, "d.xlsx", files)
	d := readFixture(t, dir, `{"path":"d.xlsx","sheet":"支出","range":"B1:C2"}`)
	if len(d.Sheets) != 2 || len(d.Parts) != 3 || d.Parts[0].Text != "交通費" || d.Parts[1].Text != "[cached] 3" || d.Parts[2].Location != "B2" {
		t.Fatal(d)
	}
	d = readFixture(t, dir, `{"path":"d.xlsx","sheet":"支出","range":"B30000"}`)
	if len(d.Parts) != 1 || d.Parts[0].Text != "30000" {
		t.Fatal(d)
	}
	d = readFixture(t, dir, `{"path":"d.xlsx","sheet":"支出"}`)
	if !d.Truncated || d.NextOffset == 0 {
		t.Fatal("expected truncation")
	}
	files["xl/_rels/workbook.xml.rels"] = `<Relationships><Relationship Id="r1" Type="test/worksheet" TargetMode="External" Target="https://example.org/data"/></Relationships>`
	officeFixture(t, dir, "external.xlsx", files)
	for _, args := range []string{`{"path":"external.xlsx"}`, `{"path":"d.xlsx","range":"C4:A1"}`, `{"path":"d.xlsx","sheet":"missing"}`} {
		if _, err := workspaceCall(t, dir, "read_document", args); err == nil {
			t.Fatal(args)
		}
	}
}

func TestDocumentBoundary(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"broken.docx": "<document>", "directive.docx": `<!DOCTYPE document><document/>`, "limit.docx": "<document><p><t>" + strings.Repeat("x", 1<<20+1) + "</t></p></document>"} {
		officeFixture(t, dir, name, map[string]string{"word/document.xml": body})
	}
	officeFixture(t, dir, "macro.docx", map[string]string{"word/vbaProject.bin": "data", "word/document.xml": "<document/>"})
	if err := os.WriteFile(filepath.Join(dir, "bad.pdf"), []byte("%PDF-damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("bad.pdf", filepath.Join(dir, "link.pdf")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../bad.pdf", "broken.docx", "directive.docx", "macro.docx", "limit.docx", "link.pdf", "bad.pdf", "unsupported.doc"} {
		if _, err := workspaceCall(t, dir, "read_document", fmt.Sprintf(`{"path":%q}`, name)); err == nil {
			t.Fatal(name)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Execute(ctx, llm.ToolCall{Name: "read_document", Arguments: []byte(`{"path":"bad.pdf"}`)}, Options{WorkingDir: dir})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
