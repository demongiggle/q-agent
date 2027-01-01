package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"q-agent/internal/telegram"
)

const maxSpeechSeconds = 120
const pcmLimit = 16000 * 2 * maxSpeechSeconds

var errAudio = errors.New("invalid, unsupported or oversized audio, or host FFmpeg unavailable")

type speechBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *speechBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buf.Len() {
		return 0, errAudio
	}
	return b.buf.Write(p)
}

// No shell, file URLs, network protocols, inherited credentials or temporary files.
// Force a demuxer and stream only one audio track through stdin and stdout.
func convertSpeech(ctx context.Context, input []byte, limit int, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	opts := []string{"-nostdin", "-v", "error", "-xerror", "-max_alloc", "33554432", "-threads", "1", "-protocol_whitelist", "pipe"}
	cmd := exec.CommandContext(ctx, "/usr/bin/ffmpeg", append(append(opts, args...), "pipe:1")...)
	cmd.Dir = "/"
	cmd.Env = []string{"LC_ALL=C"}
	cmd.Stdin = bytes.NewReader(input)
	out := &speechBuffer{limit: limit}
	cmd.Stdout = out
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || out.buf.Len() == 0 {
		return nil, errAudio
	}
	return out.buf.Bytes(), nil
}

func speechPCM(ctx context.Context, data []byte, path string) ([]byte, error) {
	format := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
	if format != "wav" && format != "ogg" && format != "mp3" {
		return nil, errAudio
	}
	pcm, err := convertSpeech(ctx, data, pcmLimit, "-f", format, "-codec_whitelist", "opus,vorbis,mp3,mp3float,pcm_s16le,pcm_s24le,pcm_f32le", "-i", "pipe:0", "-map", "0:a:0", "-ac", "1", "-ar", "16000", "-f", "s16le")
	if err != nil {
		return nil, err
	}
	if len(pcm)%2 != 0 {
		return nil, errAudio
	}
	for i := 0; i < len(pcm); i += 2 {
		sample := int16(binary.LittleEndian.Uint16(pcm[i:]))
		if sample > 16 || sample < -16 {
			return pcm, nil
		}
	}
	return nil, nil
}

// Whisper receives only normalized mono samples, never the original metadata.
func speechWAV(pcm []byte) []byte {
	h := []byte("RIFF....WAVEfmt ....\x01\x00\x01\x00........\x02\x00\x10\x00data....")
	for i, n := range map[int]int{4: 36 + len(pcm), 16: 16, 24: 16000, 28: 32000, 40: len(pcm)} {
		binary.LittleEndian.PutUint32(h[i:], uint32(n))
	}
	return append(h, pcm...)
}

func encodeSpeech(ctx context.Context, pcm []byte, format string) ([]byte, error) {
	if len(pcm) < 2 || len(pcm)%2 != 0 {
		return nil, errAudio
	}
	args := []string{"-f", "s16le", "-ar", "24000", "-ac", "1", "-i", "pipe:0", "-b:a", "96k"}
	switch format {
	case "mp3":
		args = append(args, "-c:a", "libmp3lame", "-f", "mp3")
	case "m4a":
		args = append(args, "-c:a", "aac", "-movflags", "frag_keyframe+empty_moov", "-f", "mp4")
	default:
		return nil, errAudio
	}
	return convertSpeech(ctx, pcm, 2<<20, args...)
}

// The sandbox writer owns the subordinate UID. On the host, pin the inbox
// descriptor so a workspace symlink cannot redirect synthesized audio.
func (t *uploadTools) saveSpeech(ctx context.Context, format string, data []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	name := "speech-" + rand.Text() + "." + format
	if filepath.Base(t.root) == "rootfs" {
		writer, ok := t.runtime.Workspaces.(interface {
			WriteInboxFile(context.Context, string, string, []byte, int64) (string, error)
		})
		if !ok {
			return "", errAudio
		}
		saved, err := writer.WriteInboxFile(ctx, t.root, name, data, telegram.MaxInboxBytes)
		if err != nil || !safeUploadName(saved) {
			return "", errAudio
		}
		return "inbox/" + saved, nil
	}
	const flags = unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_RDONLY
	base, err := unix.Open(t.root, flags, 0)
	if err != nil {
		return "", errAudio
	}
	defer unix.Close(base)
	if err := unix.Mkdirat(base, "inbox", 0700); err != nil && err != unix.EEXIST {
		return "", errAudio
	}
	dir, err := unix.Openat(base, "inbox", flags, 0)
	if err != nil {
		return "", errAudio
	}
	defer unix.Close(dir)
	if inboxUsage("/proc/self/fd/"+strconv.Itoa(dir))+int64(len(data)) > telegram.MaxInboxBytes {
		return "", errors.New("chat inbox full")
	}
	fd, err := unix.Openat(dir, name, unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY, 0600)
	if err != nil {
		return "", errors.New("speech output unavailable")
	}
	file := os.NewFile(uintptr(fd), name)
	_, err = file.Write(data)
	if closeErr := file.Close(); err != nil || closeErr != nil || ctx.Err() != nil {
		unix.Unlinkat(dir, name, 0)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("speech output failed")
	}
	return "inbox/" + name, nil
}
