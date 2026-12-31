package state

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"q-agent/internal/platform"
)

const MaxUploadBytes = 20 << 20

// Each upload occupies one independent outbox slot. Bytes live outside
// the workspace so later edits cannot change an already queued delivery.
type Upload struct {
	TaskID    string   `json:"task_id,omitempty"`
	Kind      string   `json:"kind"`
	Name      string   `json:"name"`
	Caption   string   `json:"caption,omitempty"`
	Size      int      `json:"size"`
	Digest    [32]byte `json:"digest"`
	Attempted bool     `json:"attempted,omitempty"`
}

func (s *Store) saveUploads(next []Reply) error {
	if err := s.atomic(filepath.Join(s.dir, "outbox.json"), next); err != nil {
		return err
	}
	s.outbox = next
	return nil
}

func (s *Store) uploadPath(id string) string {
	return filepath.Join(s.dir, "uploads", fmt.Sprintf("%x", sha256.Sum256([]byte(id))))
}

func (s *Store) QueueUpload(ctx context.Context, m platform.Message, kind, name, caption string, data []byte) error {
	return s.QueueTaskUpload(ctx, m, "", kind, name, caption, data)
}

func (s *Store) QueueTaskUpload(ctx context.Context, m platform.Message, taskID, kind, name, caption string, data []byte) error {
	if len(data) == 0 || len(data) > MaxUploadBytes || ctx.Err() != nil {
		return fmt.Errorf("invalid or cancelled upload")
	}
	id := "upload:" + rand.Text()
	path := s.uploadPath(id)
	u := Upload{TaskID: taskID, Kind: kind, Name: name, Caption: caption, Size: len(data), Digest: sha256.Sum256(data)}
	if err := atomicBytes(path, data); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, r := range s.outbox {
		if r.Upload != nil {
			count++
		}
	}
	if count >= 32 || ctx.Err() != nil {
		os.Remove(path)
		return fmt.Errorf("upload queue full or request cancelled")
	}
	if taskID != "" {
		tool := "send_" + kind
		if kind == "document" {
			tool = "send_file"
		}
		if err := s.beginEffectLocked(m, taskID, tool+" "+UTF8Prefix(name, 40), uploadKey(u.Digest)); err != nil {
			os.Remove(path)
			return err
		}
	}
	route := platform.Message{Platform: m.Platform, ChatID: m.ChatID, UserID: m.UserID, TopicID: m.TopicID, UpdateID: m.UpdateID}
	next := append(append([]Reply(nil), s.outbox...), Reply{ID: id, Route: route, Upload: &u})
	if err := s.saveUploads(next); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

// Persist the attempt before the first network byte. Telegram provides
// no idempotency key. An interrupted attempt must never be replayed.
func (s *Store) BeginUpload(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.outbox) == 0 || s.outbox[0].ID != id || s.outbox[0].Upload == nil || s.outbox[0].Upload.Attempted {
		return fmt.Errorf("upload unavailable")
	}
	next := append([]Reply(nil), s.outbox...)
	u := *next[0].Upload
	u.Attempted = true
	next[0].Upload = &u
	return s.saveUploads(next)
}

func (s *Store) UploadBytes(id string, u Upload) ([]byte, error) {
	f, err := os.Open(s.uploadPath(id))
	if err != nil {
		return nil, fmt.Errorf("missing upload snapshot")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxUploadBytes+1))
	if err != nil || len(data) != u.Size || sha256.Sum256(data) != u.Digest {
		return nil, fmt.Errorf("missing or changed upload snapshot")
	}
	return data, nil
}

// On failure, atomically replace the upload with a normal text notice.
// A failed notice can be deferred without blocking subsequent replies.
func (s *Store) FinishUpload(id, notice string) error {
	status := "unknown"
	if notice == "" {
		status = "delivered"
	}
	return s.finishUpload(id, notice, status)
}
func (s *Store) RejectUpload(id, notice string) error {
	return s.finishUpload(id, notice, "rejected")
}
func (s *Store) finishUpload(id, notice, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.outbox) == 0 || s.outbox[0].ID != id || s.outbox[0].Upload == nil || !s.outbox[0].Upload.Attempted {
		return fmt.Errorf("upload unavailable")
	}
	next := append([]Reply(nil), s.outbox...)
	if status != "unknown" {
		u := next[0].Upload
		if u.TaskID != "" {
			if err := s.finishEffectLocked(next[0].Route, u.TaskID, uploadKey(u.Digest), status); err != nil {
				return err
			}
		}
	}
	if notice == "" {
		next = next[1:]
	} else {
		next[0].Upload = nil
		next[0].Parts = []string{notice}
	}
	if err := s.saveUploads(next); err != nil {
		return err
	}
	s.preferSchedules = true
	if err := os.Remove(s.uploadPath(id)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("upload snapshot cleanup failed")
	}
	return nil
}

// RecoverUploads runs once before workers start. Discard queued files and
// notices for revoked routes. Remove snapshots left by interrupted commits.
func (s *Store) RecoverUploads(allowed func(platform.Message) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := map[string]bool{}
	next := make([]Reply, 0, len(s.outbox))
	for _, r := range s.outbox {
		if strings.HasPrefix(r.ID, "upload:") && !allowed(r.Route) {
			continue
		}
		if r.Upload != nil {
			keep[filepath.Base(s.uploadPath(r.ID))] = true
		}
		next = append(next, r)
	}
	if len(next) != len(s.outbox) {
		if err := s.saveUploads(next); err != nil {
			return err
		}
	}
	dir := filepath.Join(s.dir, "uploads")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || keep[name] {
			continue
		}
		if _, err := hex.DecodeString(name); (err != nil || len(name) != 64) && !strings.HasPrefix(name, ".atomic-") {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}
