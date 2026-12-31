package localtools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const patchFileLimit = 2 << 20

type patchEdit struct {
	Path string  `json:"path"`
	Old  string  `json:"old_text"`
	New  *string `json:"new_text"`
}

type patchFile struct {
	Path          string `json:"path"`
	Status        string `json:"status"`
	file          *os.File
	before, after []byte
}

// Open each component relative to its pinned parent. Never follow a
// symlink, including one substituted while another target is validated.
func openTarget(root *os.File, name string, mode int) (*os.File, error) {
	fd := int(root.Fd())
	parts := strings.Split(name, "/")
	for i, part := range parts {
		flags := unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_PATH
		if i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, part, flags, 0)
		if i > 0 {
			unix.Close(fd)
		}
		if err != nil {
			return nil, err
		}
		fd = next
	}
	// Validate the pinned inode before opening it for data access. In
	// particular, do not open a device or FIFO even briefly.
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return nil, errors.New("not a single-link regular file")
	}
	return os.OpenFile("/proc/self/fd/"+strconv.Itoa(fd), mode, 0)
}

func patchable(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Mode().Perm()&0222 != 0 && info.Mode()&(os.ModeSetuid|os.ModeSetgid) == 0 && info.Sys().(*syscall.Stat_t).Nlink == 1 && info.Size() <= patchFileLimit
}

func (p *patchFile) prepare(root *os.File, e patchEdit) error {
	f, err := openTarget(root, p.Path, os.O_RDWR)
	if err != nil {
		return errors.New("cannot open workspace target without links")
	}
	p.file = f
	info, err := f.Stat()
	if err != nil || !patchable(info) {
		return errors.New("expected writable single-link regular file up to 2 MiB")
	}
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return errors.New("file busy or locking unavailable")
	}
	p.before, err = io.ReadAll(io.LimitReader(f, patchFileLimit+1))
	if err != nil || len(p.before) > patchFileLimit || !utf8.Valid(p.before) || bytes.IndexByte(p.before, 0) >= 0 {
		return errors.New("expected bounded UTF-8 text")
	}
	old := []byte(e.Old)
	first := bytes.Index(p.before, old)
	if first < 0 || bytes.Index(p.before[first+1:], old) >= 0 {
		return errors.New("old_text must match exactly once")
	}
	if len(p.before)-len(old)+len(*e.New) > patchFileLimit {
		return errors.New("patched file exceeds 2 MiB")
	}
	p.after = bytes.Replace(p.before, old, []byte(*e.New), 1)
	return nil
}

// Check both the path's identity and the bytes, including changes by
// external writers that ignore the advisory lock.
func (p *patchFile) matches(root *os.File, want []byte) bool {
	current, err := openTarget(root, p.Path, os.O_RDWR)
	if err != nil {
		return false
	}
	defer current.Close()
	a, err := p.file.Stat()
	if err != nil || !patchable(a) || a.Size() != int64(len(want)) {
		return false
	}
	b, err := current.Stat()
	if err != nil || !os.SameFile(a, b) {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(current, int64(len(want))+1))
	return err == nil && bytes.Equal(data, want)
}

// Write through the locked descriptor, retaining inode, owner, mode and
// ACLs. Return the expected intermediate bytes even on a short write.
func (p *patchFile) write(from, to []byte) ([]byte, error) {
	n, err := p.file.WriteAt(to, 0)
	if err == nil && len(to) < len(from) {
		err = p.file.Truncate(int64(len(to)))
	}
	if err != nil {
		if n < len(from) {
			return append(bytes.Clone(to[:n]), from[n:]...), err
		}
		return to[:n], err
	}
	return to, p.file.Sync()
}

func applyPatch(ctx context.Context, dir string, raw []byte) (string, error) {
	var args struct {
		Edits []patchEdit `json:"edits"`
	}
	if err := workspaceArgs(raw, &args); err != nil {
		return "", err
	}
	if len(args.Edits) < 1 || len(args.Edits) > 8 {
		return "", errors.New("expected 1-8 file edits")
	}
	files := make([]patchFile, len(args.Edits))
	seen := map[string]bool{}
	for i, e := range args.Edits {
		name, _ := json.Marshal(e.Path)
		if len(name) > 512 || !fs.ValidPath(e.Path) || e.Path == "." || strings.ContainsAny(e.Path, "\\\x00") || seen[e.Path] || e.Old == "" || e.New == nil || strings.ContainsRune(e.Old, 0) || strings.ContainsRune(*e.New, 0) || e.Old == *e.New {
			return "", errors.New("expected distinct relative files and nonempty old_text with a different replacement")
		}
		seen[e.Path] = true
		files[i] = patchFile{Path: e.Path, Status: "not_written"}
	}
	root, err := os.Open(dir)
	if err != nil {
		return "", errors.New("workspace unavailable")
	}
	defer root.Close()
	defer func() {
		for i := range files {
			if f := files[i].file; f != nil {
				f.Close()
			}
		}
	}()
	report := func(err error) (string, error) { out, _ := json.Marshal(files); return string(out), err }
	for i, e := range args.Edits {
		if err := ctx.Err(); err != nil {
			return report(err)
		}
		if err := files[i].prepare(root, e); err != nil {
			files[i].Status = "rejected"
			return report(err)
		}
	}
	return report(commitPatch(ctx, root, files))
}

func commitPatch(ctx context.Context, root *os.File, files []patchFile) error {
	for i := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !files[i].matches(root, files[i].before) {
			files[i].Status = "conflict"
			return errors.New("target changed before patch")
		}
	}
	var failure error
	written := 0
	for i := range files {
		p := &files[i]
		if failure = ctx.Err(); failure != nil {
			break
		}
		if !p.matches(root, p.before) {
			p.Status = "conflict"
			failure = errors.New("target changed during patch")
			break
		}
		p.after, failure = p.write(p.before, p.after)
		written++
		if failure != nil {
			failure = errors.New("patch write failed")
			break
		}
		p.Status = "updated"
	}
	if failure == nil {
		failure = ctx.Err()
	}
	if failure == nil {
		for i := range files {
			if !files[i].matches(root, files[i].after) {
				failure = errors.New("target changed during verification")
				break
			}
		}
	}
	if failure == nil {
		return nil
	}
	// Do not overwrite a newer edit during rollback.
	for i := written - 1; i >= 0; i-- {
		p := &files[i]
		p.Status = "verify_manually"
		if !p.matches(root, p.after) {
			continue
		}
		if _, err := p.write(p.after, p.before); err == nil && p.matches(root, p.before) {
			p.Status = "restored"
		}
	}
	return failure
}
