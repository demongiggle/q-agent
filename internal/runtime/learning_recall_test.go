package runtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"q-agent/internal/learning"
	"q-agent/internal/llm"
	"q-agent/internal/platform"
	"q-agent/internal/state"
)

func TestLearningRecallInInteractiveChat(t *testing.T) {
	r, _, provider := fixture(t)
	r.Learning = globalLearningRecallConfig()
	r.Learning.Enabled = true
	r.Learning.Recall = learning.RecallConfig{ChatEnabled: true, AuditEnabled: true}
	r.Learning.Permissions.AllowDomains = []string{"example.org"}
	r.Config.Memory.MaxContextBytes = 3600

	const uri = "https://history.example.org/regency"
	const quote = "藤原氏的關白制度，見古文書第二卷。"
	const query = "請說明關白制度"
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	note, claim := seedLearningRecall(t, r, now, uri, quote, query)
	dir := filepath.Join(r.Config.StateDir, "learning")
	path := filepath.Join(dir, "knowledge", "public.json")
	ctx := context.Background()
	r.Learning.Isolation = learning.IsolationChat
	chatTools := &learningTools{base: noTools{}, runtime: r, owner: input(1, 1, 0, 1, query)}
	if out, err := chatTools.Execute(ctx, llm.ToolCall{Name: learningRecallName, Arguments: json.RawMessage(`{"query":"` + query + `"}`)}); err != nil || strings.Contains(out, uri) {
		t.Fatalf("default isolation recalled legacy global data: %q, %v", out, err)
	}
	r.Learning.Isolation = learning.IsolationGlobal
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	repo := state.NewLearningRepository(r.Config.StateDir, nil)
	allow := func(string) bool { return true }
	for _, query := range []string{"東亞史", "regency", "heian"} {
		hits, err := repo.RecallPublic(ctx, r.Learning, query, allow, 5)
		if err != nil || len(hits) != 1 || hits[0].Note.BodyRef != "note:"+note.ID {
			t.Fatalf("recall for %q = %+v, %v", query, hits, err)
		}
	}
	read, err := repo.ReadPublicNote(ctx, r.Learning, "note:"+note.ID, allow)
	if err != nil {
		t.Fatal(err)
	}
	body := read.Markdown(nil, now, 32<<10)
	if !strings.Contains(body, uri) || !strings.Contains(body, quote) || !strings.Contains(body, "refutes") {
		t.Fatalf("note lost provenance: %q", body)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) {
		t.Fatalf("rendering changed the saved snapshot: %v", err)
	}
	blocked := r.Learning
	blocked.Permissions.BlockDomains = []string{"history.example.org"}
	if _, err := repo.ReadPublicNote(ctx, blocked, note.ID, allow); !errors.Is(err, learning.ErrDenied) {
		t.Fatalf("note view did not apply its source policy: %v", err)
	}

	// Normal interactive chats never inject prior research automatically or
	// strip executable tools, even when keywords overlap stored notes.
	for _, tc := range []struct {
		chat  int64
		query string
	}{
		{1, query},
		{1, "如何編譯 Linux 驅動？"},
		{-10, query},
	} {
		if err := r.Handle(ctx, input(int64(len(provider.requests)+1), tc.chat, 0, 1, tc.query)); err != nil {
			t.Fatal(err)
		}
		r.Wait()
	}
	if len(provider.requests) != 3 {
		t.Fatalf("provider request count = %d", len(provider.requests))
	}
	for i, req := range provider.requests {
		for _, m := range req.Messages {
			if strings.Contains(m.Content, uri) || strings.Contains(m.Content, quote) {
				t.Fatalf("unexpected automatic research injection in chat request %d: %+v", i, m)
			}
		}
		if i < 2 && !hasTool(req.Tools, learningRecallName) {
			t.Fatalf("chat request %d missing %s tool", i, learningRecallName)
		}
		if i == 2 && hasTool(req.Tools, learningRecallName) {
			t.Fatalf("group chat request %d unexpectedly advertised %s tool", i, learningRecallName)
		}
	}
	photoWorkspace(t, r)
	photo := input(10, 1, 0, 1, "幫我看這張天氣圖")
	photo.PhotoIDs = []string{"photo"}
	file := input(11, 1, 0, 1, "請整理這份文件")
	file.Files = []platform.File{{FileID: "file", Name: "regency.txt"}}
	for _, upload := range []platform.Message{photo, file} {
		if len(upload.PhotoIDs) > 0 {
			r.Sink = &photoSink{}
		} else {
			r.Sink = &fileSink{files: map[string][]byte{"data": []byte("forecast")}}
		}
		before := len(provider.requests)
		if err := r.Handle(ctx, upload); err != nil {
			t.Fatal(err)
		}
		r.Wait()
		if len(provider.requests) != before+1 {
			t.Fatalf("missing upload request %d", upload.UpdateID)
		}
		req := provider.requests[before]
		last := req.Messages[len(req.Messages)-1]
		if !strings.Contains(last.Content, "inbox/") || len(last.Images) != len(upload.PhotoIDs) {
			t.Fatal("lost attachment context")
		}
		for _, msg := range req.Messages {
			if strings.Contains(msg.Content, uri) || strings.Contains(msg.Content, quote) {
				t.Errorf("upload %d injected unrelated research", upload.UpdateID)
			}
		}
		if !hasTool(req.Tools, learningRecallName) {
			t.Errorf("upload %d lost explicit recall tool", upload.UpdateID)
		}
	}
	// Explicit tool recall returns citations and records RecallUsed audit.
	toolTools := &learningTools{base: noTools{}, runtime: r, owner: input(19, 1, 0, 1, query)}
	out, err := toolTools.Execute(ctx, llm.ToolCall{Name: learningRecallName, Arguments: json.RawMessage(`{"query":"` + query + `"}`)})
	if err != nil {
		t.Fatalf("explicit recall failed: %v", err)
	}
	for _, need := range []string{uri, "read 2026-11-20", "published 2026-10-20", quote, "bytes 0–", "unresolved", "refutes"} {
		if !strings.Contains(out, need) {
			t.Fatalf("missing %q in %s", need, out)
		}
	}
	auditDir := filepath.Join(dir, "audit")
	files, err := os.ReadDir(auditDir)
	if err != nil || len(files) != 1 {
		t.Fatalf("recall events = %v, %v", files, err)
	}
	raw, err := os.ReadFile(filepath.Join(auditDir, files[0].Name()))
	var event learning.Event
	if err != nil || json.Unmarshal(raw, &event) != nil || event.Type != learning.RecallUsed ||
		len(event.ObjectRefs) != 1 || event.ObjectRefs[0] != note.ID ||
		len(event.ClaimRefs) != 1 || event.ClaimRefs[0] != claim.ID ||
		strings.Contains(string(raw), query) || strings.Contains(string(raw), quote) || strings.Contains(string(raw), uri) {
		t.Fatalf("recall event = %s, %v", raw, err)
	}
	r.Learning.Permissions.BlockDomains = []string{"example.org"}
	revokedTools := &learningTools{base: noTools{}, runtime: r, owner: input(20, 1, 0, 1, query)}
	if out, err := revokedTools.Execute(ctx, llm.ToolCall{Name: learningRecallName, Arguments: json.RawMessage(`{"query":"` + query + `"}`)}); err != nil || strings.Contains(out, uri) {
		t.Fatalf("policy revocation did not take effect on the next response: %q, %v", out, err)
	}
}

func seedLearningRecall(t *testing.T, r *Runtime, now time.Time, uri, quote, query string) (learning.Note, learning.Claim) {
	t.Helper()
	published := now.AddDate(0, -1, 0)
	record := learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: now, UpdatedAt: now}
	source := learning.Source{Record: record, ID: "source", CanonicalURI: uri, ContentHash: fmt.Sprintf("%x", sha256.Sum256([]byte(quote))),
		PublishedAt: &published, FetchedAt: now}
	evidence, err := learning.SelectSourceExcerpt(learning.FetchedDocument{Source: source, Body: []byte(quote)}, []learning.DocumentSpan{{
		Locator: learning.Locator{Selector: learning.SourceBytesSelector, End: len(quote)},
		Text:    quote,
	}}, query, func(string) bool { return true })
	if err != nil || evidence == nil {
		t.Fatalf("evidence fixture = %+v, %v", evidence, err)
	}
	claim := learning.Claim{Record: record, ID: rand.Text(), Subject: "藤原氏", Predicate: "參與", Object: "關白制度",
		Revision: 1, RevisedAt: now, Status: "unresolved", Evidence: []learning.EvidenceLink{{EvidenceID: evidence.ID, Relation: "refutes"}}}
	note := learning.Note{Record: record, ID: rand.Text(), Title: "關白制度", Summary: "整理古文書。Daily records.",
		SourceIDs: []string{source.ID}, EvidenceIDs: []string{evidence.ID}, ClaimIDs: []string{claim.ID}, TopicIDs: []string{"regency"}, Revision: 1}
	snapshot := learning.KnowledgeSnapshot{
		Version: 1, Sources: []learning.Source{source}, Evidence: []learning.Evidence{*evidence},
		Claims: []learning.Claim{claim}, Notes: []learning.Note{note},
		Topics: []learning.Topic{
			{Record: record, ID: "regency", Title: "攝政制度", TaxonomyPath: []string{"東亞史"}, Aliases: []string{"regency"}},
			{Record: record, ID: "heian", Title: "平安時代", Aliases: []string{"heian"}},
		},
		Relations: []learning.Relation{{
			Record: record, ID: "historical-period", FromID: "regency", Predicate: "period", ToID: "heian", EvidenceIDs: []string{evidence.ID},
		}},
	}
	dir := filepath.Join(r.Config.StateDir, "learning")
	path := filepath.Join(dir, "knowledge", "public.json")
	if err := state.Atomic(path, struct {
		Schema   string                     `json:"schema_version"`
		Snapshot learning.KnowledgeSnapshot `json:"snapshot"`
	}{learning.SchemaVersion, snapshot}); err != nil {
		t.Fatal(err)
	}
	return note, claim
}

func globalLearningRecallConfig() learning.Config {
	cfg := learning.DefaultConfig()
	cfg.Isolation = learning.IsolationGlobal
	return cfg
}
