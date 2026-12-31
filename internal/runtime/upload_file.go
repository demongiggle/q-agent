package runtime

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"q-agent/internal/redaction"
	"q-agent/internal/telegram"
)

func safeUploadName(name string) bool {
	if name == "" || len(name) > 255 || strings.HasPrefix(name, ".") || strings.TrimSpace(name) != name || strings.ContainsAny(name, "/\\:\"") || !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	lower := strings.ToLower(name)
	switch filepath.Ext(lower) {
	case ".key", ".pem", ".p12", ".pfx", ".kdbx", ".env", ".sqlite", ".db", ".jks":
		return false
	}
	for _, bad := range []string{"id_rsa", "id_ed25519", "id_ecdsa", "id_dsa", "credential", "secret", "password", "token", "private_key", "private-key", "config.toml", "kubeconfig", "cookies"} {
		if strings.Contains(lower, bad) {
			return false
		}
	}
	return true
}

// Walk descriptors instead of checking a path and later reopening it.
// Never follow even an intermediate link, including rootfs/workspace.
func readUpload(root, path string, limit int) ([]byte, error) {
	denied := fmt.Errorf("attachment must be a readable regular workspace file within size limits")
	if root == "" || !fs.ValidPath(path) || path == "." || len(path) > 4096 {
		return nil, denied
	}
	if filepath.Base(root) == "rootfs" {
		path = "workspace/" + path
	}
	const flags = unix.O_CLOEXEC | unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK
	fd, err := unix.Open(root, flags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, denied
	}
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if !safeUploadName(part) {
			unix.Close(fd)
			return nil, denied
		}
		mode := flags
		if i < len(parts)-1 {
			mode |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, part, mode, 0)
		unix.Close(fd)
		if err != nil {
			return nil, denied
		}
		fd = next
	}
	f := os.NewFile(uintptr(fd), "attachment")
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size < 1 || st.Size > int64(limit) {
		return nil, denied
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || int64(len(data)) != st.Size {
		return nil, denied
	}
	return data, nil
}

func validOffice(ctx context.Context, p *redaction.Policy, data []byte, entry string) bool {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(z.File) > 2048 {
		return false
	}
	var types, main bool
	var remaining int64 = 32 << 20
	for _, f := range z.File {
		if ctx.Err() != nil || f.UncompressedSize64 > uint64(remaining) || !fs.ValidPath(strings.TrimSuffix(f.Name, "/")) || strings.HasSuffix(strings.ToLower(f.Name), "vbaproject.bin") {
			return false
		}
		if f.FileInfo().IsDir() {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return false
		}
		b, err := io.ReadAll(io.LimitReader(r, remaining+1))
		r.Close()
		remaining -= int64(len(b))
		if err != nil || remaining < 0 || p.ContainsUploadSecret(b) {
			return false
		}
		if f.Name == "[Content_Types].xml" && len(b) > 0 {
			types = true
		}
		if f.Name == entry && len(b) > 0 {
			main = true
		}
	}
	return types && main
}

// Inspect the container's handler box to distinguish MP4 video from M4A.
func mp4Track(data []byte, kind string, depth int) bool {
	if depth > 4 {
		return false
	}
	for len(data) >= 8 {
		n := uint64(binary.BigEndian.Uint32(data))
		box := string(data[4:8])
		header := 8
		if n == 1 && len(data) >= 16 {
			n = binary.BigEndian.Uint64(data[8:])
			header = 16
		}
		if n < uint64(header) || n > uint64(len(data)) {
			return false
		}
		payload := data[header:n]
		switch box {
		case "moov", "trak", "mdia":
			if mp4Track(payload, kind, depth+1) {
				return true
			}
		case "hdlr":
			if len(payload) >= 12 && string(payload[8:12]) == kind {
				return true
			}
		}
		data = data[n:]
	}
	return false
}

func validUpload(ctx context.Context, p *redaction.Policy, kind, ext string, data []byte) bool {
	if ctx.Err() != nil || p.ContainsUploadSecret(data) {
		return false
	}
	document := kind == "document"
	switch ext {
	case ".png", ".jpg", ".jpeg":
		if !document && kind != "photo" {
			return false
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || (format == "png") != (ext == ".png") || (format != "png" && format != "jpeg") {
			return false
		}
		w, h := int64(cfg.Width), int64(cfg.Height)
		return document || (len(data) <= telegram.MaxPhotoBytes && w > 0 && h > 0 && w+h <= 10000 && w <= 20*h && h <= 20*w)
	case ".mp3":
		if !document && kind != "audio" {
			return false
		}
		if len(data) >= 10 && string(data[:3]) == "ID3" {
			size := 0
			for _, v := range data[6:10] {
				if v >= 128 {
					return false
				}
				size = size*128 + int(v)
			}
			if size+10 > len(data) {
				return false
			}
			data = data[size+10:]
		}
		return len(data) >= 4 && data[0] == 255 && data[1]&0xe6 == 0xe2 && data[1]&0x18 != 8 && data[2]&0xf0 != 0 && data[2]&0xf0 != 0xf0 && data[2]&12 != 12
	case ".mp4", ".m4a":
		if len(data) < 12 || string(data[4:8]) != "ftyp" {
			return false
		}
		if ext == ".mp4" {
			return (document || kind == "video") && mp4Track(data, "vide", 0)
		}
		return (document || kind == "audio") && mp4Track(data, "soun", 0) && !mp4Track(data, "vide", 0)
	}
	if !document {
		return false
	}
	switch ext {
	case ".pdf":
		return bytes.HasPrefix(data, []byte("%PDF-")) && bytes.Contains(data, []byte("%%EOF"))
	case ".xlsx", ".docx", ".pptx":
		return validOffice(ctx, p, data, map[string]string{".xlsx": "xl/workbook.xml", ".docx": "word/document.xml", ".pptx": "ppt/presentation.xml"}[ext])
	case ".txt", ".md", ".csv", ".tsv", ".json", ".html", ".xml", ".log", ".yaml", ".yml", ".py", ".go", ".js", ".css", ".ics", ".svg":
		return utf8.Valid(data) && !bytes.Contains(data, []byte{0})
	}
	return false
}
