package runtime

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
	"q-agent/internal/telegram"
)

var errGeneratedFile = errors.New("could not store generated file")

// The sandbox writer owns the subordinate UID. On the host, pin the inbox
// descriptor so a workspace symlink cannot redirect generated files.
func (t *uploadTools) saveGenerated(ctx context.Context, prefix, format string, data []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	name := prefix + "-" + rand.Text() + "." + format
	if filepath.Base(t.root) == "rootfs" {
		writer, ok := t.runtime.Workspaces.(interface {
			WriteInboxFile(context.Context, string, string, []byte, int64) (string, error)
		})
		if !ok {
			return "", errGeneratedFile
		}
		saved, err := writer.WriteInboxFile(ctx, t.root, name, data, telegram.MaxInboxBytes)
		if err != nil || !safeUploadName(saved) {
			return "", errGeneratedFile
		}
		return "inbox/" + saved, nil
	}
	const flags = unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_RDONLY
	base, err := unix.Open(t.root, flags, 0)
	if err != nil {
		return "", errGeneratedFile
	}
	defer unix.Close(base)
	if err := unix.Mkdirat(base, "inbox", 0700); err != nil && err != unix.EEXIST {
		return "", errGeneratedFile
	}
	dir, err := unix.Openat(base, "inbox", flags, 0)
	if err != nil {
		return "", errGeneratedFile
	}
	defer unix.Close(dir)
	if inboxUsage("/proc/self/fd/"+strconv.Itoa(dir))+int64(len(data)) > telegram.MaxInboxBytes {
		return "", errors.New("chat inbox full")
	}
	fd, err := unix.Openat(dir, name, unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY, 0600)
	if err != nil {
		return "", errGeneratedFile
	}
	file := os.NewFile(uintptr(fd), name)
	_, err = file.Write(data)
	if closeErr := file.Close(); err != nil || closeErr != nil || ctx.Err() != nil {
		unix.Unlinkat(dir, name, 0)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errGeneratedFile
	}
	return "inbox/" + name, nil
}
