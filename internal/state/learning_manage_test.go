package state

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"q-agent/internal/learning"
	"q-agent/internal/localtools"
)

type stubVerifyFetcher map[string]struct {
	body []byte
	err  error
}

func (f stubVerifyFetcher) Fetch(_ context.Context, uri string, _ int64) (learning.FetchedDocument, learning.Budget, error) {
	item, ok := f[uri]
	if !ok {
		return learning.FetchedDocument{}, learning.Budget{Requests: 1}, learning.ErrSourceGone
	}
	if item.err != nil {
		return learning.FetchedDocument{}, learning.Budget{Requests: 1}, item.err
	}
	return learning.FetchedDocument{
		Source: learning.Source{CanonicalURI: uri, FetchedAt: time.Now().UTC()},
		Body:   item.body,
	}, learning.Budget{Requests: 1, Documents: 1}, nil
}

func makeSeedEvidence(t *testing.T, src learning.Source, body []byte, query string) learning.Evidence {
	t.Helper()
	text := string(body)
	doc := learning.FetchedDocument{Source: src, Body: body}
	ev, err := learning.SelectSourceExcerpt(doc, []learning.DocumentSpan{{
		Locator: learning.Locator{Selector: learning.SourceBytesSelector, Start: 0, End: len(text)},
		Text:    text,
	}}, query, func(string) bool { return true })
	if err != nil || ev == nil {
		t.Fatalf("SelectSourceExcerpt failed: %+v %v", ev, err)
	}
	return *ev
}

func testLearningConfig() learning.Config {
	cfg := learning.DefaultConfig()
	cfg.Enabled = true
	cfg.Isolation = learning.IsolationChat
	cfg.Recall.ChatEnabled = true
	cfg.Schedule.Enabled = true
	cfg.Schedule.TimeZone = "Asia/Taipei"
	cfg.Schedule.WindowStart = "02:00"
	cfg.Schedule.WindowEnd = "05:00"
	cfg.Schedule.IdleMinutes = 30
	cfg.Permissions.IncludePrivateChats = true
	cfg.Permissions.IncludeGroupChats = true
	return cfg
}

func seedChatNoteSnapshot(t *testing.T, coord *LearningCoordinator, partition learning.Partition, noteID, title string, sources []learning.Source, evidence []learning.Evidence, claims []learning.Claim) {
	t.Helper()
	ctx := context.Background()
	now := coord.now().UTC()
	runID := rand.Text()
	planID := rand.Text()
	opID := rand.Text()
	if err := coord.Create(ctx, partition, runID, planID); err != nil {
		t.Fatal(err)
	}
	lease, err := coord.Acquire(ctx, runID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = coord.Release(ctx, lease) }()
	snap, err := coord.Get(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []learning.RunState{learning.RunPlanned, learning.RunRunning, learning.RunValidating} {
		next := snap.Run
		next.State = st
		if err := coord.Checkpoint(ctx, lease, snap.Version, next); err != nil {
			t.Fatal(err)
		}
		snap, err = coord.Get(ctx, runID)
		if err != nil {
			t.Fatal(err)
		}
	}
	next := snap.Run
	next.State = learning.RunCommitting
	next.Checkpoint = &learning.Checkpoint{OperationID: opID, Spent: next.Spent}
	if err := coord.Checkpoint(ctx, lease, snap.Version, next); err != nil {
		t.Fatal(err)
	}
	var srcIDs, evIDs, clIDs []string
	for _, s := range sources {
		srcIDs = append(srcIDs, s.ID)
	}
	for _, e := range evidence {
		evIDs = append(evIDs, e.ID)
	}
	for _, c := range claims {
		clIDs = append(clIDs, c.ID)
	}
	current, err := coord.repo.Snapshot(ctx, partition)
	if err != nil {
		t.Fatal(err)
	}
	updated := current
	updated.Sources = append(updated.Sources, sources...)
	updated.Evidence = append(updated.Evidence, evidence...)
	updated.Claims = append(updated.Claims, claims...)
	updated.Notes = append(updated.Notes, learning.Note{
		Record:      learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: now, UpdatedAt: now},
		ID:          noteID,
		Title:       title,
		Summary:     "Saved summary for " + title,
		SourceIDs:   srcIDs,
		EvidenceIDs: evIDs,
		ClaimIDs:    clIDs,
		Revision:    1,
	})
	if _, err := coord.repo.Commit(ctx, partition, current.Version, lease, opID, updated); err != nil {
		t.Fatal(err)
	}
	snap, err = coord.Get(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	done := snap.Run
	done.State = learning.RunCompleted
	done.CoverageScore = 1
	if err := coord.Checkpoint(ctx, lease, snap.Version, done); err != nil {
		t.Fatal(err)
	}
}

func TestLearningCreateDeduplicationScheduleBudgetAndOvernightPickup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	coord := NewLearningCoordinator(dir)
	fixed := time.Now().UTC().Truncate(time.Second)
	coord.now = func() time.Time { return fixed }
	cfg := testLearningConfig()
	cfg.Permissions.ExcludedTerms = []string{"classified"}
	allow := func(string) bool { return true }
	p1 := ChatResearchPartition(cfg, "telegram", 101)

	// Excluded terms and invalid topics are rejected.
	if _, err := coord.CreateLearningTopic(ctx, cfg, p1, "classified project", allow); !errors.Is(err, learning.ErrDenied) {
		t.Fatalf("expected ErrDenied for excluded term, got %v", err)
	}
	for _, bad := range []string{"", "   ", "user@example.com", "/etc/passwd", "12345"} {
		if _, err := coord.CreateLearningTopic(ctx, cfg, p1, bad, allow); err == nil {
			t.Errorf("expected error for invalid topic %q", bad)
		}
	}

	// Create queues topic with schedule & budget and NO immediate research.
	created, err := coord.CreateLearningTopic(ctx, cfg, p1, "ML-KEM parameter sets", allow)
	if err != nil {
		t.Fatal(err)
	}
	if !created.Created || created.Deduplicated || created.ImmediateResearch || created.State != learning.RunQueued ||
		!created.Schedule.Enabled || created.Schedule.Window != "02:00-05:00" || created.Schedule.Timezone != "Asia/Taipei" ||
		created.Budget.PerQuestion.Requests != cfg.PerQuestion.Requests || created.Budget.GlobalDaily.Requests != cfg.GlobalDaily.Requests {
		t.Fatalf("unexpected create result: %+v", created)
	}

	// Deduplication ignores case, extra whitespace, and trailing punctuation.
	dup, err := coord.CreateLearningTopic(ctx, cfg, p1, "  ml-kem   parameter sets? ", allow)
	if err != nil {
		t.Fatal(err)
	}
	if dup.Created || !dup.Deduplicated || dup.ImmediateResearch || dup.RunID != created.RunID {
		t.Fatalf("expected deduplication, got %+v", dup)
	}

	// Overnight scheduler picks the user-queued topic BEFORE automatic discovery.
	var searched string
	discover := &NightTopicDiscovery{
		Eligible: []learning.Partition{p1},
		Queries: func(context.Context) (learning.Partition, []string, error) {
			t.Fatal("user-queued topic must run before automatic discovery")
			return learning.Partition{}, nil, nil
		},
	}
	search := discoverySearch(func(_ context.Context, query string, _ int) ([]learning.SearchHit, learning.Budget, error) {
		searched = query
		return nil, learning.Budget{Requests: 1}, nil
	})
	if err := coord.RunScheduledResearchWithDiscovery(ctx, cfg, "2026-06-16", allow, search,
		localtools.LearningFetch{}, localtools.LearningDocumentReader{}, discover); err != nil {
		t.Fatal(err)
	}
	if searched != "ML-KEM parameter sets" {
		st, stErr := coord.ResearchStatus(ctx, cfg, created.RunID, allow)
		t.Fatalf("overnight research searched %q, want user-queued topic (status=%+v err=%v)", searched, st, stErr)
	}

	// Queue cap prevents unbounded topic creation.
	pCap := ChatResearchPartition(cfg, "telegram", 202)
	for i := 0; i < maxQueuedTopicsPerPartition; i++ {
		if _, err := coord.CreateLearningTopic(ctx, cfg, pCap, fmt.Sprintf("Topic alpha %d", i), allow); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if _, err := coord.CreateLearningTopic(ctx, cfg, pCap, "Topic overflow", allow); err == nil {
		t.Fatal("expected queue cap error")
	}
}

func TestLearningListStatusStopReasonAndChatIsolation(t *testing.T) {
	ctx := context.Background()
	coord := NewLearningCoordinator(t.TempDir())
	fixed := time.Now().UTC().Truncate(time.Second)
	coord.now = func() time.Time { return fixed }
	cfg := testLearningConfig()
	allow := func(string) bool { return true }
	p1 := ChatResearchPartition(cfg, "telegram", 1)
	p2 := ChatResearchPartition(cfg, "telegram", 2)

	t1, err := coord.CreateLearningTopic(ctx, cfg, p1, "Dilithium lattice signatures", allow)
	if err != nil {
		t.Fatal(err)
	}
	coord.now = func() time.Time { return fixed.Add(time.Minute) }
	t2, err := coord.CreateLearningTopic(ctx, cfg, p1, "Kyber key encapsulation", allow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.CreateLearningTopic(ctx, cfg, p2, "Chat two private topic", allow); err != nil {
		t.Fatal(err)
	}

	// Mark t1 as unresolved with a concrete stop reason.
	rec, err := coord.load(t1.RunID)
	if err != nil {
		t.Fatal(err)
	}
	rec.Run.State = learning.RunUnresolved
	rec.Run.StopReason = "insufficient_independent_sources"
	rec.Run.UpdatedAt = fixed.Add(2 * time.Minute)
	if err := coord.save(rec); err != nil {
		t.Fatal(err)
	}

	// List in Chat 1 sees only Chat 1's topics, newest first.
	list, err := coord.ListLearningTopics(ctx, cfg, p1, "all", 10, 0, allow)
	if err != nil {
		t.Fatal(err)
	}
	if list.Total != 2 || len(list.Items) != 2 || list.Items[0].RunID != t1.RunID || list.Items[0].StopReason != "insufficient_independent_sources" {
		t.Fatalf("unexpected list: %+v", list)
	}
	// Filter by stopped shows only t1; queued shows only t2.
	stopped, err := coord.ListLearningTopics(ctx, cfg, p1, "stopped", 10, 0, allow)
	if err != nil || stopped.Total != 1 || stopped.Items[0].RunID != t1.RunID {
		t.Fatalf("stopped filter: %+v %v", stopped, err)
	}
	queued, err := coord.ListLearningTopics(ctx, cfg, p1, "queued", 10, 0, allow)
	if err != nil || queued.Total != 1 || queued.Items[0].RunID != t2.RunID {
		t.Fatalf("queued filter: %+v %v", queued, err)
	}

	// Status reports stop_reason, queue state, and partition summary.
	st1, err := coord.LearningTopicStatus(ctx, cfg, p1, t1.RunID, allow)
	if err != nil || st1.StopReason != "insufficient_independent_sources" || st1.State != learning.RunUnresolved {
		t.Fatalf("status t1: %+v %v", st1, err)
	}
	st2, err := coord.LearningTopicStatus(ctx, cfg, p1, t2.RunID, allow)
	if err != nil || st2.InNightQueue != "queued" {
		t.Fatalf("status t2: %+v %v", st2, err)
	}
	overall, err := coord.LearningTopicStatus(ctx, cfg, p1, "", allow)
	if err != nil || overall.Counts["total"] != 2 || overall.Counts["queued"] != 1 || overall.Counts["stopped"] != 1 {
		t.Fatalf("overall status: %+v %v", overall, err)
	}

	// Cross-chat isolation: Chat 2 cannot inspect or delete Chat 1's runs.
	if _, err := coord.LearningTopicStatus(ctx, cfg, p2, t1.RunID, allow); !errors.Is(err, learning.ErrDenied) {
		t.Fatalf("expected ErrDenied for cross-chat status, got %v", err)
	}
	if _, err := coord.DeleteLearningTopic(ctx, cfg, p2, t1.RunID, false, false, allow); !errors.Is(err, learning.ErrDenied) {
		t.Fatalf("expected ErrDenied for cross-chat delete preview, got %v", err)
	}

	// Excluded terms hide matching topics immediately.
	cfg.Permissions.ExcludedTerms = []string{"dilithium"}
	listAfterExclude, err := coord.ListLearningTopics(ctx, cfg, p1, "all", 10, 0, allow)
	if err != nil || listAfterExclude.Total != 1 || listAfterExclude.Items[0].RunID != t2.RunID {
		t.Fatalf("excluded term did not hide topic: %+v %v", listAfterExclude, err)
	}
	if _, err := coord.LearningTopicStatus(ctx, cfg, p1, t1.RunID, allow); !errors.Is(err, learning.ErrDenied) {
		t.Fatalf("excluded term did not block status: %v", err)
	}
}

func TestLearningDeletePreviewAndScopeHandling(t *testing.T) {
	ctx := context.Background()
	coord := NewLearningCoordinator(t.TempDir())
	fixed := time.Now().UTC().Truncate(time.Second)
	coord.now = func() time.Time { return fixed }
	cfg := testLearningConfig()
	allow := func(string) bool { return true }
	p1 := ChatResearchPartition(cfg, "telegram", 1)

	body := []byte("Dilithium official notes content")
	sum := sha256.Sum256(body)
	noteID := rand.Text()
	src := learning.Source{
		Record:       learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: fixed, UpdatedAt: fixed},
		ID:           rand.Text(),
		CanonicalURI: "https://example.org/dilithium",
		Title:        "Dilithium Spec",
		FetchedAt:    fixed,
		ContentHash:  hex.EncodeToString(sum[:]),
		TrustClass:   "public_reference",
	}
	ev := makeSeedEvidence(t, src, body, "Dilithium")
	seedChatNoteSnapshot(t, coord, p1, noteID, "Dilithium overview", []learning.Source{src}, []learning.Evidence{ev}, nil)

	topic, err := coord.CreateLearningTopic(ctx, cfg, p1, "Dilithium overview", allow)
	if err != nil {
		t.Fatal(err)
	}

	// Preview (confirm=false) explains topic, queued work, and existing notes without mutating.
	preview, err := coord.DeleteLearningTopic(ctx, cfg, p1, topic.RunID, false, false, allow)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Deleted || !preview.Preview || preview.Scope.ExistingNotesCount != 1 ||
		len(preview.Scope.ExistingNoteIDs) != 1 || preview.Scope.ExistingNoteIDs[0] != noteID ||
		preview.Scope.QueuedWorkAction == "" || preview.Scope.TopicAction == "" || preview.Scope.ExistingNotes == "" {
		t.Fatalf("unexpected delete preview: %+v", preview)
	}
	// Run is still queued after preview.
	if st, err := coord.LearningTopicStatus(ctx, cfg, p1, topic.RunID, allow); err != nil || st.State != learning.RunQueued {
		t.Fatalf("preview mutated run: %+v %v", st, err)
	}

	// Confirmed delete with archiveNotes=false cancels & removes topic, preserves existing note.
	delKeep, err := coord.DeleteLearningTopic(ctx, cfg, p1, topic.RunID, false, true, allow)
	if err != nil {
		t.Fatal(err)
	}
	if !delKeep.Deleted || delKeep.Preview || !delKeep.RemovedFromQueue || delKeep.NewState != learning.RunCancelled ||
		len(delKeep.ArchivedNoteIDs) != 0 || len(delKeep.PreservedNoteIDs) != 1 {
		t.Fatalf("unexpected confirmed delete (preserve notes): %+v", delKeep)
	}
	if list, err := coord.ListLearningTopics(ctx, cfg, p1, "all", 10, 0, allow); err != nil || list.Total != 0 {
		t.Fatalf("deleted topic still listed: %+v %v", list, err)
	}
	if notes, err := coord.repo.LatestLearning(ctx, cfg, p1, allow, 5); err != nil || len(notes) != 1 {
		t.Fatalf("existing note should be preserved: %+v %v", notes, err)
	}

	// Recreate after deletion and delete with archiveNotes=true archives the note.
	topic2, err := coord.CreateLearningTopic(ctx, cfg, p1, "Dilithium overview", allow)
	if err != nil || !topic2.Created {
		t.Fatalf("recreate after delete: %+v %v", topic2, err)
	}
	delArchive, err := coord.DeleteLearningTopic(ctx, cfg, p1, topic2.RunID, true, true, allow)
	if err != nil {
		t.Fatal(err)
	}
	if !delArchive.Deleted || len(delArchive.ArchivedNoteIDs) != 1 || delArchive.ArchivedNoteIDs[0] != noteID {
		t.Fatalf("expected note archived: %+v", delArchive)
	}
	if notes, err := coord.repo.LatestLearning(ctx, cfg, p1, allow, 5); err != nil || len(notes) != 0 {
		t.Fatalf("archived note still returned by recall: %+v %v", notes, err)
	}
}

func TestLearningVerifyPreservesSourcesDatesConflictsPolicyAndBudget(t *testing.T) {
	ctx := context.Background()
	coord := NewLearningCoordinator(t.TempDir())
	origTime := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	pub1 := origTime.AddDate(0, 0, -20)
	pub2 := origTime.AddDate(0, 0, -10)
	coord.now = func() time.Time { return origTime }

	cfg := testLearningConfig()
	cfg.Permissions.BlockDomains = []string{"blocked.example"}
	allow := func(string) bool { return true }
	p1 := ChatResearchPartition(cfg, "telegram", 1)
	p2 := ChatResearchPartition(cfg, "telegram", 2)

	body1 := []byte("Version 1 states latency is 10ms")
	body2 := []byte("Independent benchmark reports latency is 40ms")
	body3 := []byte("Blocked domain commentary")
	sum1, sum2, sum3 := sha256.Sum256(body1), sha256.Sum256(body2), sha256.Sum256(body3)
	noteID := rand.Text()

	sources := []learning.Source{
		{
			Record:       learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: origTime, UpdatedAt: origTime},
			ID:           rand.Text(),
			CanonicalURI: "https://example.org/spec",
			Title:        "Official Spec",
			PublishedAt:  &pub1,
			FetchedAt:    origTime,
			ContentHash:  hex.EncodeToString(sum1[:]),
			TrustClass:   "public_reference",
		},
		{
			Record:       learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: origTime, UpdatedAt: origTime},
			ID:           rand.Text(),
			CanonicalURI: "https://bench.example.net/report",
			Title:        "Independent Benchmark",
			PublishedAt:  &pub2,
			FetchedAt:    origTime,
			ContentHash:  hex.EncodeToString(sum2[:]),
			TrustClass:   "public_reference",
		},
		{
			Record:       learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: origTime, UpdatedAt: origTime},
			ID:           rand.Text(),
			CanonicalURI: "https://blocked.example/post",
			Title:        "Blocked Post",
			FetchedAt:    origTime,
			ContentHash:  hex.EncodeToString(sum3[:]),
		},
	}
	evidence := []learning.Evidence{
		makeSeedEvidence(t, sources[0], body1, "latency"),
		makeSeedEvidence(t, sources[1], body2, "latency"),
	}
	claims := []learning.Claim{
		{
			Record:           learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: origTime, UpdatedAt: origTime},
			ID:               rand.Text(),
			Subject:          "Protocol X",
			Predicate:        "has latency",
			Object:           "10ms",
			Status:           "disputed",
			ConfidenceReason: "1 independent supporting, 1 opposing",
			Qualifiers: map[string]string{
				conflictQualifier: "Sources report conflicting latency measurements",
			},
			Evidence: []learning.EvidenceLink{
				{EvidenceID: evidence[0].ID, Relation: "supports"},
				{EvidenceID: evidence[1].ID, Relation: "refutes"},
			},
			Revision:  1,
			RevisedAt: origTime,
		},
	}
	seedChatNoteSnapshot(t, coord, p1, noteID, "Protocol X Latency", sources, evidence, claims)

	verifyTime := origTime.Add(30 * time.Minute)
	coord.now = func() time.Time { return verifyTime }

	var blockedFetched atomic.Bool
	fetcher := stubVerifyFetcher{
		"https://example.org/spec":         {body: []byte("Version 2 revised latency to 25ms")},
		"https://bench.example.net/report": {body: body2},
		"https://blocked.example/post": {err: func() error {
			blockedFetched.Store(true)
			return errors.New("should never be fetched")
		}()},
	}

	res, err := coord.VerifyLearningEvidence(ctx, cfg, p1, noteID, "", allow, fetcher)
	if err != nil {
		t.Fatal(err)
	}
	if !res.HasEvidence || !res.ConflictsDetected || len(res.Sources) != 3 || len(res.Claims) != 1 {
		t.Fatalf("unexpected verify result: %+v", res)
	}
	// Source 1 changed -> preserves original dates/excerpt AND surfaces fresh_excerpt.
	if res.Sources[0].CheckResult != "changed" || !res.Sources[0].FetchedAt.Equal(origTime) ||
		res.Sources[0].PublishedAt == nil || !res.Sources[0].PublishedAt.Equal(pub1) ||
		res.Sources[0].PriorExcerpt == "" || res.Sources[0].FreshExcerpt == "" {
		t.Fatalf("source 1 verification failed: %+v", res.Sources[0])
	}
	// Source 2 unchanged -> last_verified_at updated, original fetched/published preserved.
	if res.Sources[1].CheckResult != "unchanged" || !res.Sources[1].FetchedAt.Equal(origTime) ||
		!res.Sources[1].LastVerifiedAt.Equal(verifyTime) {
		t.Fatalf("source 2 verification failed: %+v", res.Sources[1])
	}
	// Source 3 blocked by domain policy -> never fetched, preserved in output.
	if res.Sources[2].CheckResult != "blocked_by_policy" {
		t.Fatalf("source 3 should be blocked_by_policy: %+v", res.Sources[2])
	}
	// Claim preserves BOTH supporting and refuting evidence with URLs and dates.
	cl := res.Claims[0]
	if !cl.Conflict || len(cl.SupportingEvidence) != 1 || len(cl.RefutingEvidence) != 1 ||
		cl.SupportingEvidence[0].URI != "https://example.org/spec" ||
		cl.RefutingEvidence[0].URI != "https://bench.example.net/report" ||
		cl.RefutingEvidence[0].PublishedAt == nil || !cl.RefutingEvidence[0].PublishedAt.Equal(pub2) {
		t.Fatalf("claim conflict evidence not preserved: %+v", cl)
	}

	// Cross-chat isolation denies Chat 2 from verifying Chat 1's note.
	if _, err := coord.VerifyLearningEvidence(ctx, cfg, p2, noteID, "", allow, fetcher); !errors.Is(err, learning.ErrDenied) {
		t.Fatalf("expected ErrDenied for cross-chat verify, got %v", err)
	}

	// Exhausted daily budget stops fetching cleanly without losing prior evidence.
	tight := cfg
	tight.PerQuestion.Requests = 1
	tight.PerRun.Requests = 1
	tight.GlobalDaily.Requests = 1
	tightRes, err := coord.VerifyLearningEvidence(ctx, tight, p1, noteID, "", allow, fetcher)
	if err != nil {
		t.Fatal(err)
	}
	if !tightRes.BudgetExhausted || tightRes.StopReason != "budget_exhausted" || len(tightRes.Claims) != 1 {
		t.Fatalf("expected budget_exhausted with preserved claims: %+v", tightRes)
	}
}
