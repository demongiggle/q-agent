package localtools

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strconv"
	"strings"
)

type officeFiles map[string]*zip.File

func (d *docResult) office(ctx context.Context, a docArgs, data []byte, ext string) error {
	if bytes.HasPrefix(data, []byte{0xd0, 0xcf, 0x11, 0xe0}) {
		return errors.New("encrypted or legacy Office document is unsupported")
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return badDoc
	}
	if len(z.File) > 2048 {
		return docLimit
	}
	files := officeFiles{}
	remaining := uint64(32 << 20)
	for _, f := range z.File {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if f.UncompressedSize64 > remaining {
			return docLimit
		}
		remaining -= f.UncompressedSize64
		if f.Flags&1 != 0 || strings.HasSuffix(strings.ToLower(f.Name), "vbaproject.bin") {
			return errors.New("encrypted or macro-enabled Office file is unsupported")
		}
		if !fs.ValidPath(strings.TrimSuffix(f.Name, "/")) || files[f.Name] != nil {
			return badDoc
		}
		files[f.Name] = f
	}
	if files["[Content_Types].xml"] == nil {
		return badDoc
	}
	if ext == ".docx" {
		return d.word(ctx, files)
	}
	return d.excel(ctx, files, a)
}

func xmlAttr(e xml.StartElement, name string) string {
	for _, a := range e.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// Only stream explicitly selected local ZIP members. Never resolve DTDs,
// external relationships, drawings, macros or embedded documents.
func (files officeFiles) scan(ctx context.Context, name, root string, visit func(xml.Token) error) error {
	f := files[name]
	if f == nil {
		return badDoc
	}
	r, err := f.Open()
	if err != nil {
		return badDoc
	}
	defer r.Close()
	dec := xml.NewDecoder(io.LimitReader(r, int64(f.UncompressedSize64)+1))
	depth := 0
	seen := false
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		t, err := dec.Token()
		if err == io.EOF && depth == 0 && seen {
			return nil
		}
		if err != nil {
			return badDoc
		}
		switch v := t.(type) {
		case xml.Directive:
			return badDoc
		case xml.StartElement:
			if depth == 0 {
				if seen || v.Name.Local != root {
					return badDoc
				}
				seen = true
			}
			depth++
			if depth > 96 || len(v.Attr) > 128 {
				return docLimit
			}
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(v)) != 0 {
				return badDoc
			}
		}
		if err := visit(t); err != nil {
			return err
		}
	}
}

func (d *docResult) word(ctx context.Context, files officeFiles) error {
	var b strings.Builder
	var p, table int
	type position struct{ table, row, col int }
	var tables []position
	var inP, inText bool
	err := files.scan(ctx, "word/document.xml", "document", func(tok xml.Token) error {
		switch v := tok.(type) {
		case xml.StartElement:
			switch v.Name.Local {
			case "tbl":
				table++
				tables = append(tables, position{table: table})
			case "tr":
				if len(tables) == 0 {
					return badDoc
				}
				pos := &tables[len(tables)-1]
				pos.row++
				pos.col = 0
			case "tc":
				if len(tables) == 0 {
					return badDoc
				}
				tables[len(tables)-1].col++
			case "p":
				p++
				inP = true
				b.Reset()
			case "t":
				inText = true
			case "tab":
				b.WriteByte('\t')
			case "br", "cr":
				b.WriteByte('\n')
			}
		case xml.CharData:
			if inP && inText {
				b.Write(v)
			}
		case xml.EndElement:
			switch v.Name.Local {
			case "t":
				inText = false
			case "tbl":
				tables = tables[:len(tables)-1]
			case "p":
				inP = false
				if !d.Truncated && b.Len() > 0 {
					loc := fmt.Sprintf("paragraph %d", p)
					if len(tables) > 0 {
						pos := tables[len(tables)-1]
						loc = fmt.Sprintf("table %d row %d cell %d %s", pos.table, pos.row, pos.col, loc)
					}
					d.add(loc, redactDoc(b.String()))
				}
			}
		}
		if b.Len() > 1<<20 {
			return docLimit
		}
		return nil
	})
	if err == nil && d.count == 0 {
		return errors.New("no readable DOCX paragraphs or table cells")
	}
	return err
}

type cellPos struct{ x, y int }

func parseCell(ref string) (cellPos, error) {
	var p cellPos
	i := 0
	for i < len(ref) && ref[i] >= 'A' && ref[i] <= 'Z' {
		p.x = p.x*26 + int(ref[i]-'A') + 1
		if p.x > 16384 {
			return p, badDoc
		}
		i++
	}
	if i == 0 || i == len(ref) || ref[i] < '1' || ref[i] > '9' {
		return p, badDoc
	}
	n, err := strconv.Atoi(ref[i:])
	if err != nil || n > 1048576 {
		return p, badDoc
	}
	p.y = n
	return p, nil
}

func (d *docResult) excel(ctx context.Context, files officeFiles, a docArgs) error {
	lo, hi := cellPos{1, 1}, cellPos{16384, 1048576}
	if a.Range != "" {
		start, end, both := strings.Cut(strings.ToUpper(a.Range), ":")
		if !both {
			end = start
		}
		l, e1 := parseCell(start)
		h, e2 := parseCell(end)
		if e1 != nil || e2 != nil || l.x > h.x || l.y > h.y {
			return errors.New("invalid A1 cell range")
		}
		lo, hi = l, h
	}
	var id, target string
	sheetBudget := 0
	err := files.scan(ctx, "xl/workbook.xml", "workbook", func(tok xml.Token) error {
		if v, ok := tok.(xml.StartElement); ok && v.Name.Local == "sheet" {
			name := xmlAttr(v, "name")
			if name == "" || len(name) > 128 {
				return badDoc
			}
			if d.Sheet == "" && (a.Sheet == "" || a.Sheet == name) {
				d.Sheet = name
				id = xmlAttr(v, "id")
			}
			encoded, _ := json.Marshal(name)
			sheetBudget += len(encoded) + 1
			if sheetBudget <= 1024 {
				d.Sheets = append(d.Sheets, name)
			} else {
				d.MoreSheets = true
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("worksheet not found")
	}
	err = files.scan(ctx, "xl/_rels/workbook.xml.rels", "Relationships", func(tok xml.Token) error {
		if v, ok := tok.(xml.StartElement); ok && v.Name.Local == "Relationship" && xmlAttr(v, "Id") == id {
			if target != "" || xmlAttr(v, "TargetMode") == "External" || !strings.HasSuffix(xmlAttr(v, "Type"), "/worksheet") {
				return badDoc
			}
			target = xmlAttr(v, "Target")
			if strings.HasPrefix(target, "/") {
				target = target[1:]
			} else {
				target = path.Join("xl", target)
			}
			if !strings.HasPrefix(target, "xl/worksheets/") || !fs.ValidPath(target) {
				return badDoc
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	shared, err := files.sharedStrings(ctx)
	if err != nil {
		return err
	}
	var ref, kind string
	var b strings.Builder
	var selected, capture, formula bool
	return files.scan(ctx, target, "worksheet", func(tok xml.Token) error {
		switch v := tok.(type) {
		case xml.StartElement:
			switch v.Name.Local {
			case "c":
				ref, kind = xmlAttr(v, "r"), xmlAttr(v, "t")
				p, err := parseCell(ref)
				if err != nil {
					return badDoc
				}
				selected = !d.Truncated && p.x >= lo.x && p.x <= hi.x && p.y >= lo.y && p.y <= hi.y
				formula = false
				b.Reset()
			case "f":
				formula = true
			case "v", "t":
				capture = true
			}
		case xml.CharData:
			if selected && capture {
				b.Write(v)
			}
		case xml.EndElement:
			switch v.Name.Local {
			case "v", "t":
				capture = false
			case "c":
				if !selected {
					return nil
				}
				selected = false
				text := b.String()
				if kind == "s" {
					idx, err := strconv.Atoi(text)
					if err != nil || idx < 0 || idx >= len(shared) {
						return badDoc
					}
					text = shared[idx]
				}
				if formula {
					if text == "" {
						text = "[formula without cached value]"
					} else {
						text = "[cached] " + text
					}
				}
				d.add(ref, redactDoc(text))
			}
		}
		if b.Len() > 1<<20 {
			return docLimit
		}
		return nil
	})
}

func (files officeFiles) sharedStrings(ctx context.Context) ([]string, error) {
	const name = "xl/sharedStrings.xml"
	if files[name] == nil {
		return nil, nil
	}
	var shared []string
	var b strings.Builder
	var capture bool
	err := files.scan(ctx, name, "sst", func(tok xml.Token) error {
		switch v := tok.(type) {
		case xml.StartElement:
			if v.Name.Local == "t" {
				capture = true
			}
		case xml.CharData:
			if capture {
				b.Write(v)
			}
		case xml.EndElement:
			switch v.Name.Local {
			case "t":
				capture = false
			case "si":
				if len(shared) >= 200000 {
					return docLimit
				}
				shared = append(shared, b.String())
				b.Reset()
			}
		}
		if b.Len() > 1<<20 {
			return docLimit
		}
		return nil
	})
	return shared, err
}
