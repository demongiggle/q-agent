package state

import (
	"errors"
	"os"
	"q-agent/internal/platform"
	"testing"
)

func TestUploadAckFailure(t *testing.T) {
	dir := t.TempDir()
	open := func() *Store {
		s, err := Open(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	for _, chat := range []int64{1, 2} {
		if err := s.QueueUpload(t.Context(), platform.Message{ChatID: chat, Platform: "telegram"}, "document", "file.txt", "", []byte("hello")); err != nil {
			t.Fatal(err)
		}
	}
	first, _ := s.Pending()
	fail := func(string, any) error { return errors.New("disk failure") }
	s.atomic = fail
	if s.BeginUpload(first.ID) == nil {
		t.Fatal("attempt without persistence")
	}
	s = open()
	r, _ := s.Pending()
	if r.Upload.Attempted {
		t.Fatal("attempted without commit")
	}
	if err := s.BeginUpload(r.ID); err != nil {
		t.Fatal(err)
	}
	s.atomic = fail
	if s.FinishUpload(r.ID, "") == nil {
		t.Fatal("ack not persisted")
	}
	s = open()
	if err := s.RecoverUploads(func(m platform.Message) bool { return m.ChatID == 1 }); err != nil {
		t.Fatal(err)
	}
	r, _ = s.Pending()
	if !r.Upload.Attempted || s.BeginUpload(r.ID) == nil {
		t.Fatal("attempt replayed")
	}
	if err := os.WriteFile(s.uploadPath(r.ID), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UploadBytes(r.ID, *r.Upload); err == nil {
		t.Fatal("accepted changed bytes")
	}
	if err := s.FinishUpload(r.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := open().Pending(); ok {
		t.Fatal("revoked route retained")
	}
}
