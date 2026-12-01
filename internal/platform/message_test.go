package platform

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDurableRouteIdentity(t *testing.T) {
	// Existing store filenames use the hash of "telegram:-10" plus a topic suffix.
	const workspace = "04f9542405197795d980c5aa14cf0bcdadf44358a988dab0f24d11909fe3a23a"
	m := Message{Platform: "telegram", ChatID: -10, TopicID: 7, UserID: 1, PhotoIDs: []string{"private-photo"}, Files: []File{{FileID: "private-file"}}, ReplyTo: &ReplyContext{Text: "private-reply"}, NonForumGroup: true}
	if m.WorkspaceKey() != workspace || m.ConversationKey() != workspace+":7" {
		t.Fatalf("workspace=%s topic=%s", m.WorkspaceKey(), m.ConversationKey())
	}
	data, err := json.Marshal(m)
	if err != nil || strings.Contains(string(data), "private-") {
		t.Fatalf("route=%s err=%v", data, err)
	}
	var reopened Message
	if err := json.Unmarshal(data, &reopened); err != nil {
		t.Fatal(err)
	}
	if reopened.ConversationKey() != m.ConversationKey() || reopened.NonForumGroup || reopened.ReplyTo != nil || reopened.PhotoIDs != nil || reopened.Files != nil {
		t.Fatalf("reopened=%+v", reopened)
	}
	reopened.UserID++
	reopened.TopicID = 8
	if reopened.WorkspaceKey() != workspace || reopened.ConversationKey() != workspace+":8" {
		t.Fatal("topics must share workspace and isolate history")
	}
	reopened.Platform = "another"
	if reopened.WorkspaceKey() == workspace {
		t.Fatal("route crossed platform")
	}
}
