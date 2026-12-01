package runtime

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"q-agent/internal/platform"
)

type countingFileSink struct {
	data      []byte
	downloads []string
}

func (*countingFileSink) Typing(context.Context, platform.Message) error { return nil }

func (s *countingFileSink) DownloadFile(ctx context.Context, id string) ([]byte, error) {
	s.downloads = append(s.downloads, id)
	return s.data, nil
}

func TestInboundCommandPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, text, callback, reply string
		user                        int64
		chats, tasks                int
	}{
		{"unauthorized", "ordinary", "", "", 2, 0, 0},
		{"callback", "/new", "ignored", "", 1, 1, 0},
		{"models", "/models", "", "Model buttons are unavailable", 1, 1, 0},
		{"models with argument", "/models more", "", "answer", 1, 1, 1},
		{"settings with argument", "  /settings other", "", "Use /settings or /settings reset.", 1, 1, 0},
		{"new", "/new", "", "Conversation cleared.", 1, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, w, p := fixture(t)
			sink := &countingFileSink{}
			r.Sink = sink
			m := input(42, 1, 0, tc.user, tc.text)
			m.CallbackID = tc.callback
			m.Files = []platform.File{{FileID: "file", Name: "attached.txt"}}
			m.PhotoIDs = []string{"photo"}
			m.ReplyTo = &platform.ReplyContext{Text: "synthetic previous reply", FromSelf: true}
			must(t, r.Handle(t.Context(), m))
			r.Wait()
			records, err := r.Store.ListChats()
			must(t, err)
			if len(records) != tc.chats || (len(records) > 0 && records[0].Key != m.WorkspaceKey()) {
				t.Fatalf("chats=%+v", records)
			}
			reply, ok := r.Store.Pending()
			if ok != (tc.reply != "") || (ok && (reply.Route.UpdateID != 42 || !strings.Contains(reply.Parts[0], tc.reply))) {
				t.Fatalf("reply=%+v", reply)
			}
			if ok {
				must(t, r.Store.Delivered(reply.ID))
			}
			// Reusing the same update ID with a valid sender and ordinary text
			// must not record the chat, download the file or enqueue another reply.
			m.UserID, m.Text, m.CallbackID = 1, "replayed", ""
			must(t, r.Handle(t.Context(), m))
			r.Wait()
			after, err := r.Store.ListChats()
			must(t, err)
			_, pending := r.Store.Pending()
			if r.Store.Cursor() != 42 || pending || !reflect.DeepEqual(records, after) || w.calls != tc.tasks || len(p.requests) != tc.tasks || len(sink.downloads) != 0 {
				t.Fatalf("cursor=%d pending=%v chats=%+v workspace=%d model=%d downloads=%v", r.Store.Cursor(), pending, after, w.calls, len(p.requests), sink.downloads)
			}
			history, err := r.Store.Load(m.ConversationKey())
			must(t, err)
			if len(history.Pairs) != tc.tasks || (tc.tasks > 0 && (!strings.Contains(history.Pairs[0].User, tc.text) || !strings.Contains(history.Pairs[0].User, m.ReplyTo.Text))) {
				t.Fatalf("history=%+v", history.Pairs)
			}
		})
	}
}
