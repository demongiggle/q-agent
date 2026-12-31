package runtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"q-agent/internal/learning"
	"q-agent/internal/llm"
	"q-agent/internal/mcpclient"
	"q-agent/internal/platform"
	"q-agent/internal/state"
)

type runtimeStubFetcher map[string][]byte

func (f runtimeStubFetcher) Fetch(_ context.Context, uri string, _ int64) (learning.FetchedDocument, learning.Budget, error) {
	body, ok := f[uri]
	if !ok {
		return learning.FetchedDocument{}, learning.Budget{Requests: 1}, learning.ErrSourceGone
	}
	return learning.FetchedDocument{
		Source: learning.Source{CanonicalURI: uri, FetchedAt: time.Now().UTC()},
		Body:   body,
	}, learning.Budget{Requests: 1, Documents: 1}, nil
}

func enableRuntimeLearning(r *Runtime) {
	r.Learning = learning.DefaultConfig()
	r.Learning.Enabled = true
	r.Learning.Isolation = learning.IsolationChat
	r.Learning.Recall.ChatEnabled = true
	r.Learning.Schedule.Enabled = true
	r.Learning.Schedule.TimeZone = "Asia/Taipei"
	r.Learning.Permissions.IncludePrivateChats = true
	r.Learning.Permissions.IncludeGroupChats = true
}

func TestLearningManageDiscoveryEndToEnd(t *testing.T) {
	r, _, _ := fixture(t)
	enableRuntimeLearning(r)
	r.Config.Limits.ToolDiscovery = "always"

	p := &learningToolProvider{replies: []llm.Message{
		{ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: toolSearchName, Arguments: json.RawMessage(`{"query":"learning_create"}`)},
			{ID: "c2", Name: toolSearchName, Arguments: json.RawMessage(`{"query":"learning_status"}`)},
		}},
		{ToolCalls: []llm.ToolCall{
			{ID: "c3", Name: toolInvokeName, Arguments: json.RawMessage(`{"name":"learning_create","arguments":{"topic":"NIST FIPS 203 ML-KEM"}}`)},
		}},
		{ToolCalls: []llm.ToolCall{
			{ID: "c4", Name: toolInvokeName, Arguments: json.RawMessage(`{"name":"learning_status","arguments":{}}`)},
		}},
		{Content: "Queued NIST FIPS 203 ML-KEM for overnight learning."},
	}}
	r.Providers = func(state.Conversation) (llm.Provider, error) { return p, nil }

	owner := input(30, 1, 0, 1, "Queue NIST FIPS 203 ML-KEM for learning and check status")
	must(t, r.Handle(t.Context(), owner))
	r.Wait()

	if len(p.requests) != 4 {
		t.Fatalf("expected 4 steps, got %d", len(p.requests))
	}
	firstTools, err := json.Marshal(p.requests[0].Tools)
	must(t, err)
	for i, req := range p.requests {
		for _, name := range []string{learningCreateName, learningListName, learningStatusName, learningDeleteName, learningVerifyName} {
			if hasTool(req.Tools, name) {
				t.Fatalf("step %d leaked deferred tool %s into native schemas", i, name)
			}
		}
		gotTools, err := json.Marshal(req.Tools)
		must(t, err)
		if string(gotTools) != string(firstTools) {
			t.Fatalf("step %d changed wire tool schemas", i)
		}
	}

	// Verify the topic was durably queued in Chat 1's isolated partition.
	coord := state.NewLearningCoordinator(r.Config.StateDir)
	list, err := coord.ListLearningTopics(t.Context(), r.Learning, state.ChatResearchPartition(r.Learning, owner.Platform, owner.ChatID), "queued", 10, 0, r.learningAllowFunc())
	must(t, err)
	if list.Total != 1 || list.Items[0].Topic != "NIST FIPS 203 ML-KEM" {
		t.Fatalf("unexpected queued topics: %+v", list)
	}
}

func TestLearningManagePermissionsExclusionsCancelLockAndMCP(t *testing.T) {
	r, _, _ := fixture(t)
	owner := input(1, 1, 0, 1, "")
	allNames := []string{learningCreateName, learningListName, learningStatusName, learningDeleteName, learningVerifyName}

	// Disabled learning.enabled hides and denies all 5 tools.
	r.Learning = learning.DefaultConfig()
	r.Learning.Enabled = false
	disabled := &learningTools{base: noTools{}, runtime: r, owner: owner}
	for _, name := range allNames {
		if hasTool(disabled.Schemas(), name) {
			t.Fatalf("disabled learning exposed %s", name)
		}
		if _, err := disabled.Execute(t.Context(), discoveryCall(name, `{}`)); !errors.Is(err, learning.ErrDenied) {
			t.Fatalf("disabled learning executed %s: %v", name, err)
		}
	}

	// Unauthorized user, private/group chat opt-out, and excluded topic are denied.
	enableRuntimeLearning(r)
	unauth := &learningTools{base: noTools{}, runtime: r, owner: input(2, 999, 0, 999, "")}
	if hasTool(unauth.Schemas(), learningCreateName) {
		t.Fatal("unauthorized user saw learning_create")
	}
	r.Learning.Permissions.IncludePrivateChats = false
	noPrivate := &learningTools{base: noTools{}, runtime: r, owner: owner}
	if hasTool(noPrivate.Schemas(), learningCreateName) {
		t.Fatal("private opt-out exposed learning_create")
	}
	r.Learning.Permissions.IncludePrivateChats = true
	r.Learning.Permissions.ExcludedTopics = []learning.ConversationTopic{{ChatID: 1, TopicID: 7}}
	exclTopic := &learningTools{base: noTools{}, runtime: r, owner: input(3, 1, 7, 1, "")}
	if hasTool(exclTopic.Schemas(), learningCreateName) {
		t.Fatal("excluded topic exposed learning_create")
	}
	r.Learning.Permissions.ExcludedTopics = nil

	// Context cancellation and timeout are enforced.
	lt := &learningTools{base: noTools{}, runtime: r, owner: owner}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := lt.Execute(cancelled, discoveryCall(learningListName, `{}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	expired, cancelExp := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExp()
	if _, err := lt.Execute(expired, discoveryCall(learningListName, `{}`)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}

	// Post-learning_recall lock blocks all 5 learning management tools.
	locked := &learningTools{base: noTools{}, runtime: r, owner: owner, recalled: true}
	for _, name := range allNames {
		if _, err := locked.Execute(t.Context(), discoveryCall(name, `{}`)); !errors.Is(err, learning.ErrDenied) {
			t.Fatalf("recalled lock failed to block %s: %v", name, err)
		}
	}

	// Post-learning_verify lock locks the toolbox once untrusted evidence is returned.
	verifyNoteID := rand.Text()
	seedVerifyNote(t, r, owner, verifyNoteID, "https://example.org/doc", "Verified body")
	r.learningFetch = runtimeStubFetcher{"https://example.org/doc": []byte("Verified body")}
	ltVerify := &learningTools{base: noTools{}, runtime: r, owner: owner}
	out, err := ltVerify.Execute(t.Context(), discoveryCall(learningVerifyName, `{"note_id":"`+verifyNoteID+`"}`))
	must(t, err)
	if !strings.Contains(out, `"check_result":"unchanged"`) {
		t.Fatalf("unexpected verify output: %s", out)
	}
	if len(ltVerify.Schemas()) != 0 {
		t.Fatal("learning_verify did not lock toolbox after returning evidence")
	}
	if _, err := ltVerify.Execute(t.Context(), discoveryCall(learningCreateName, `{"topic":"Should fail"}`)); !errors.Is(err, learning.ErrDenied) {
		t.Fatalf("expected ErrDenied after learning_verify lock, got %v", err)
	}

	// MCP reservation protects all 5 tool names.
	reserved := mcpclient.ReservedSet(learningCreateName, learningListName, learningStatusName, learningDeleteName, learningVerifyName)
	for _, name := range allNames {
		if !reserved[name] {
			t.Fatalf("MCP reserved set missing %s", name)
		}
	}
}

func TestLearningManageIndependentFromCompanion(t *testing.T) {
	r, _, _ := fixture(t)
	enableRuntimeLearning(r)
	r.Config.Proactive.Enabled = true
	owner := input(40, 1, 0, 1, "check learning")

	// Seed an existing Companion activity record and outbox baseline.
	compAt := time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC)
	compRunID, err := r.Store.StartCompanionRun(owner.WorkspaceKey(), compAt)
	must(t, err)
	must(t, r.Store.FinishCompanionRun(owner.WorkspaceKey(), compRunID, "silent", "baseline"))
	beforeComp, err := r.Store.CompanionRuns(owner.WorkspaceKey())
	must(t, err)

	compNoteID := rand.Text()
	seedVerifyNote(t, r, owner, compNoteID, "https://example.org/comp", "Original excerpt")
	r.learningFetch = runtimeStubFetcher{"https://example.org/comp": []byte("Original excerpt")}

	lt := &learningTools{base: noTools{}, runtime: r, owner: owner}
	createOut, err := lt.Execute(t.Context(), discoveryCall(learningCreateName, `{"topic":"Independent learning topic"}`))
	must(t, err)
	var created state.LearningTopicCreateResult
	must(t, json.Unmarshal([]byte(createOut), &created))
	_, err = lt.Execute(t.Context(), discoveryCall(learningListName, `{}`))
	must(t, err)
	_, err = lt.Execute(t.Context(), discoveryCall(learningStatusName, `{"run_id":"`+created.RunID+`"}`))
	must(t, err)
	_, err = lt.Execute(t.Context(), discoveryCall(learningDeleteName, `{"run_id":"`+created.RunID+`","confirm":false}`))
	must(t, err)
	_, err = lt.Execute(t.Context(), discoveryCall(learningDeleteName, `{"run_id":"`+created.RunID+`","confirm":true}`))
	must(t, err)
	_, err = lt.Execute(t.Context(), discoveryCall(learningVerifyName, `{"note_id":"`+compNoteID+`"}`))
	must(t, err)

	// Companion activity history & quotas must remain completely untouched.
	afterComp, err := r.Store.CompanionRuns(owner.WorkspaceKey())
	must(t, err)
	if len(afterComp) != len(beforeComp) || afterComp[0].ID != beforeComp[0].ID || afterComp[0].Result != beforeComp[0].Result {
		t.Fatalf("learning tools mutated Companion activity: before=%+v after=%+v", beforeComp, afterComp)
	}
	if next, ok := r.Store.Pending(); ok {
		t.Fatalf("learning tools queued an unexpected reply/companion message: %+v", next)
	}
}

func seedVerifyNote(t *testing.T, r *Runtime, owner platform.Message, noteID, uri, text string) {
	t.Helper()
	ctx := t.Context()
	coord := state.NewLearningCoordinator(r.Config.StateDir)
	partition := state.ChatResearchPartition(r.Learning, owner.Platform, owner.ChatID)
	now := time.Now().UTC().Add(-time.Hour)
	runID := rand.Text()
	planID := rand.Text()
	opID := rand.Text()
	must(t, coord.Create(ctx, partition, runID, planID))
	lease, err := coord.Acquire(ctx, runID, time.Hour)
	must(t, err)
	defer func() { _ = coord.Release(ctx, lease) }()
	snap, err := coord.Get(ctx, runID)
	must(t, err)
	for _, st := range []learning.RunState{learning.RunPlanned, learning.RunRunning, learning.RunValidating} {
		next := snap.Run
		next.State = st
		must(t, coord.Checkpoint(ctx, lease, snap.Version, next))
		snap, err = coord.Get(ctx, runID)
		must(t, err)
	}
	next := snap.Run
	next.State = learning.RunCommitting
	next.Checkpoint = &learning.Checkpoint{OperationID: opID, Spent: next.Spent}
	must(t, coord.Checkpoint(ctx, lease, snap.Version, next))

	sum := sha256.Sum256([]byte(text))
	src := learning.Source{
		Record:       learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: now, UpdatedAt: now},
		ID:           "srcrt1234567890" + noteID[len(noteID)-2:],
		CanonicalURI: uri,
		Title:        "Spec Doc",
		FetchedAt:    now,
		ContentHash:  hex.EncodeToString(sum[:]),
		TrustClass:   "public_reference",
	}
	evPtr, err := learning.SelectSourceExcerpt(
		learning.FetchedDocument{Source: src, Body: []byte(text)},
		[]learning.DocumentSpan{{Locator: learning.Locator{Selector: learning.SourceBytesSelector, Start: 0, End: len(text)}, Text: text}},
		text, func(string) bool { return true },
	)
	must(t, err)
	ev := *evPtr
	repo := coord.Repository()
	cur, err := repo.Snapshot(ctx, partition)
	must(t, err)
	cur.Sources = append(cur.Sources, src)
	cur.Evidence = append(cur.Evidence, ev)
	cur.Notes = append(cur.Notes, learning.Note{
		Record:      learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: now, UpdatedAt: now},
		ID:          noteID,
		Title:       "Spec Doc",
		Summary:     text,
		SourceIDs:   []string{src.ID},
		EvidenceIDs: []string{ev.ID},
		Revision:    1,
	})
	_, err = repo.Commit(ctx, partition, cur.Version, lease, opID, cur)
	must(t, err)
	snap, err = coord.Get(ctx, runID)
	must(t, err)
	done := snap.Run
	done.State = learning.RunCompleted
	done.CoverageScore = 1
	must(t, coord.Checkpoint(ctx, lease, snap.Version, done))
}
