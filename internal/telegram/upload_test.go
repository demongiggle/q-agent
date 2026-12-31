package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"q-agent/internal/platform"
	"q-agent/internal/state"
)

func TestUploadOutboxRecovery(t *testing.T) {
	var mu sync.Mutex
	var events []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		method := filepath.Base(r.URL.Path)
		switch method {
		case "sendMessage":
			var msg struct {
				Text string `json:"text"`
			}
			if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
				t.Error(err)
			}
			events = append(events, msg.Text)
		default:
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				return
			}
			field := strings.ToLower(strings.TrimPrefix(method, "send"))
			f, h, err := r.FormFile(field)
			if err != nil {
				t.Error(err)
				return
			}
			data, err := io.ReadAll(f)
			f.Close()
			if err != nil || string(data) != "bytes-"+field || h.Filename != field+".bin" || r.FormValue("chat_id") != "-42" || r.FormValue("message_thread_id") != "7" || r.FormValue("caption") != "a<b" || r.FormValue("parse_mode") != "" {
				t.Error("incorrect multipart upload")
			}
			events = append(events, method)
			switch field {
			case "photo":
				w.WriteHeader(400)
				fmt.Fprint(w, `{"ok":false,"error_code":400}`)
				return
			case "video":
				fmt.Fprint(w, "{")
				return
			}
		}
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":5}}`)
	}))
	defer srv.Close()
	c := New("test")
	c.HTTP = srv.Client()
	c.BaseURL = srv.URL
	dir := t.TempDir()
	open := func() *state.Store {
		s, err := state.Open(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	m := platform.Message{Platform: "telegram", ChatID: -42, TopicID: 7, UpdateID: 123}
	for _, kind := range []string{"document", "audio", "photo", "video", "audio"} {
		if err := s.QueueUpload(t.Context(), m, kind, kind+".bin", "a<b", []byte("bytes-"+kind)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Queue(m, []string{"final one", "final two"}); err != nil {
		t.Fatal(err)
	}
	s = open()
	first, _ := s.Pending()
	if err := c.deliverUpload(t.Context(), s, first); err != nil {
		t.Fatal(err)
	}
	s = open()
	interrupted, _ := s.Pending()
	if err := s.BeginUpload(interrupted.ID); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after the POST but before saving its acknowledgement.
	s = open()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); c.Deliver(ctx, s, func(err error) { t.Error(err) }) }()
	for ctx.Err() == nil {
		if _, ok := s.Pending(); !ok {
			break
		}
		time.Sleep(time.Millisecond * 10)
	}
	cancel()
	<-done
	if _, ok := open().Pending(); ok {
		t.Fatal("outbox not drained")
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"sendDocument", "無法確認附件「audio.bin", "sendPhoto", "附件「photo.bin」傳送失敗", "sendVideo", "無法確認附件「video.bin", "sendAudio", "final one", "final two"}
	if len(events) != len(want) {
		t.Fatal(events)
	}
	for i, s := range want {
		if !strings.HasPrefix(events[i], s) {
			t.Fatal(events)
		}
	}
	files, err := os.ReadDir(filepath.Join(dir, "uploads"))
	if err != nil || len(files) != 0 {
		t.Fatal("snapshot leak")
	}
}

func TestUploadTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := New("test")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	c.HTTP.Timeout = 100 * time.Millisecond
	s, err := state.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.QueueUpload(t.Context(), platform.Message{ChatID: 1, Platform: "telegram"}, "document", "a.txt", "", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	first, _ := s.Pending()
	if err := c.deliverUpload(t.Context(), s, first); err != nil {
		t.Fatal(err)
	}
	r, ok := s.Pending()
	if !ok || r.Upload != nil || len(r.Parts) != 1 || !strings.Contains(r.Parts[0], "無法確認") {
		t.Fatal("timeout was retried or lost")
	}
}
