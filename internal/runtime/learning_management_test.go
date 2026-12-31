package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"q-agent/internal/learning"
	"q-agent/internal/localtools"
	"q-agent/internal/state"
)

func managedFixture(t *testing.T) *memoryTools {
	t.Helper()
	r, _, _ := fixture(t)
	r.Sink = &confirmSink{}
	r.Learning = learning.DefaultConfig()
	r.Learning.Enabled = true
	r.Learning.Schedule.Enabled = true
	r.Learning.Permissions.IncludePrivateChats = true
	r.Learning.Permissions.IncludeGroupChats = true
	return &memoryTools{scheduleTools: &scheduleTools{runtime: r, base: noTools{}, owner: input(10, 1, 0, 1, "")}, interactive: true}
}

func TestLearningManagement(t *testing.T) {
	tools := managedFixture(t)
	r := tools.runtime
	ctx := t.Context()
	for _, name := range learningManagementNames {
		if !hasTool(tools.Schemas(), name) {
			t.Fatal(name)
		}
	}
	create := discoveryCall("learning_create", `{"topic":"Regency appointments?"}`)
	out, err := tools.Execute(ctx, create)
	must(t, err)
	var result struct{ Current state.LearningTopic }
	must(t, json.Unmarshal([]byte(out), &result))
	if !result.Current.Scheduled || !strings.Contains(out, "per_question_limit") || !strings.Contains(out, "window_start") {
		t.Fatal(out)
	}
	id := result.Current.ID
	args := `{"id":"` + id + `"}`
	out, err = tools.Execute(ctx, discoveryCall("learning_create", `{"topic":"regency   APPOINTMENTS"}`))
	must(t, err)
	if !strings.Contains(out, id) {
		t.Fatal(out)
	}
	if _, err = tools.Execute(ctx, discoveryCall("learning_create", `{"topic":"Other subject"}`)); !errors.Is(err, state.ErrTopicCapacity) {
		t.Fatal(err)
	}
	owner := tools.owner
	for _, chat := range []int64{-10, 1} {
		tools.owner = input(10, chat, 1, 1, "")
		out, err = tools.Execute(ctx, discoveryCall("learning_list", "{}"))
		must(t, err)
		if out != "[]" {
			t.Fatal(out)
		}
		for _, name := range []string{"learning_status", "learning_delete", "learning_verify"} {
			if _, err = tools.Execute(ctx, discoveryCall(name, args)); err == nil {
				t.Fatal(name)
			}
		}
	}
	tools.owner = owner
	_, err = tools.Execute(ctx, discoveryCall("learning_delete", args))
	must(t, err)
	sink := r.Sink.(*confirmSink)
	if !strings.Contains(sink.text, result.Current.Question) || !strings.Contains(sink.text, "保留") {
		t.Fatal(sink.text)
	}
	_, err = tools.Execute(ctx, discoveryCall("learning_status", args))
	must(t, err)
	owner.CallbackID, owner.CallbackData = "click", sink.keyboard.Rows[0][0].Data
	must(t, r.handleCallback(ctx, owner))
	out, err = tools.Execute(ctx, discoveryCall("learning_list", "{}"))
	must(t, err)
	if out != "[]" {
		t.Fatal(out)
	}
	status, err := state.NewLearningCoordinator(r.Config.StateDir).ResearchStatus(ctx, r.Learning, id, r.learningAllowFunc())
	must(t, err)
	if status.State != learning.RunCancelled {
		t.Fatal(status)
	}
}

func TestLearningManagementGuards(t *testing.T) {
	tools := managedFixture(t)
	cfg := &tools.runtime.Learning
	create := discoveryCall("learning_create", `{"topic":"Regency appointments"}`)
	ctx := t.Context()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := tools.Execute(cancelled, create); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	denied := func() {
		t.Helper()
		if _, err := tools.Execute(ctx, create); err == nil {
			t.Fatal("accepted invalid request")
		}
	}
	cfg.Enabled = false
	denied()
	cfg.Enabled = true
	tools.interactive = false
	denied()
	tools.interactive = true
	cfg.Schedule.Enabled = false
	denied()
	cfg.Schedule.Enabled = true
	cfg.Permissions.BlockDomains = []string{localtools.LearningSearchDomain}
	denied()
	cfg.Permissions.BlockDomains = nil
	cfg.Permissions.ExcludedTerms = []string{"regency"}
	denied()
	cfg.Permissions.ExcludedTerms = nil
	cfg.Permissions.ExcludedTopics = []learning.ConversationTopic{{ChatID: 1}}
	denied()
	cfg.Permissions.ExcludedTopics = nil
	for _, raw := range []string{`{"topic":"https://secret.example"}`, `{"topic":"news","id":"x"}`, `{"topic":""}`} {
		if _, err := tools.Execute(ctx, discoveryCall("learning_create", raw)); err == nil {
			t.Fatal(raw)
		}
	}
	locked := &learningTools{base: tools, runtime: tools.runtime, owner: tools.owner, recalled: true}
	if _, err := locked.Execute(ctx, create); !errors.Is(err, learning.ErrDenied) {
		t.Fatal(err)
	}
}

func TestLearningManagementVerify(t *testing.T) {
	tools := managedFixture(t)
	r := tools.runtime
	ctx := t.Context()
	// Both simulated nights consume the same real UTC day quota.
	r.Learning.PerQuestion.Requests = 12
	now := time.Now().UTC()
	inside := time.Date(now.Year(), now.Month(), now.Day(), 3, 0, 0, 0, time.UTC)
	must(t, r.Store.RecordChat(tools.owner, inside.Add(-time.Hour)))
	items, err := tools.learningOperation(ctx, "learning_create", "Historical regency appointments")
	must(t, err)
	first := items[0].ID
	search := nightSearch(func(context.Context, string, int) ([]learning.SearchHit, learning.Budget, error) {
		return []learning.SearchHit{{URI: "https://example.org/records"}, {URI: "https://example.net/archives"}}, learning.Budget{Requests: 1}, nil
	})
	version := 1
	fetch := nightFetch(func(_ context.Context, uri string, _ int64) (learning.FetchedDocument, learning.Budget, error) {
		body := "The historical regency appointments are recorded by the royal court."
		if strings.Contains(uri, "archives") {
			body = "The archives confirm the regency appointments in the historical record."
		}
		if version == 2 {
			body = strings.ReplaceAll(body, "are recorded", "are disputed")
			body = strings.ReplaceAll(body, "confirm", "dispute")
		}
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		at := time.Now().UTC()
		return learning.FetchedDocument{MediaType: "text/plain", Body: []byte(body), Source: learning.Source{
			Record: learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: at, UpdatedAt: at},
			ID:     fmt.Sprintf("%x", sha256.Sum256([]byte(uri+":"+hash))), CanonicalURI: uri, FetchedAt: at, ContentHash: hash, TrustClass: "public_reference",
		}}, learning.Budget{Requests: 2, Documents: 1}, nil
	})
	must(t, r.runNightResearch(ctx, inside, search, fetch))
	items, err = tools.learningOperation(ctx, "learning_status", first)
	must(t, err)
	if items[0].State != learning.RunCompleted {
		t.Fatal(items)
	}
	items, err = tools.learningOperation(ctx, "learning_verify", first)
	must(t, err)
	if items[0].ID == first {
		t.Fatal("reused run")
	}
	if _, err = tools.learningOperation(ctx, "learning_delete", first); err == nil {
		t.Fatal("stale deletion")
	}
	version++
	must(t, r.runNightResearch(ctx, inside.Add(24*time.Hour), search, fetch))
	snap, err := state.NewLearningRepository(r.Config.StateDir, nil).Snapshot(ctx, state.ChatResearchPartition(r.Learning, "telegram", 1))
	must(t, err)
	if len(snap.Notes) != 2 || len(snap.Sources) != 4 || len(snap.Evidence) != 4 {
		status, _ := tools.learningOperation(ctx, "learning_status", items[0].ID)
		t.Log(status)
		t.Fatalf("notes %d sources %d evidence %d", len(snap.Notes), len(snap.Sources), len(snap.Evidence))
	}
	for _, source := range snap.Sources {
		if source.FetchedAt.IsZero() || source.CanonicalURI == "" {
			t.Fatal("missing provenance")
		}
	}
}

func TestLearningManagementRevokedBeforeDispatch(t *testing.T) {
	tools := managedFixture(t)
	r := tools.runtime
	ctx := t.Context()
	r.Learning.Isolation = learning.IsolationGlobal
	inside := time.Date(2026, 11, 22, 3, 0, 0, 0, time.UTC)
	must(t, r.Store.RecordChat(tools.owner, inside.Add(-time.Hour)))
	items, err := tools.learningOperation(ctx, "learning_create", "Historical regency appointments")
	must(t, err)
	tools.owner = input(10, -10, 0, 1, "")
	list, err := tools.learningOperation(ctx, "learning_list", "")
	must(t, err)
	if len(list) != 0 {
		t.Fatal("global notes exposed another chat's management records")
	}
	r.Learning.Permissions.IncludePrivateChats = false
	search := nightSearch(func(context.Context, string, int) ([]learning.SearchHit, learning.Budget, error) {
		t.Fatal("search after opt-out")
		return nil, learning.Budget{}, nil
	})
	must(t, r.runNightResearch(ctx, inside, search, nil))
	status, err := state.NewLearningCoordinator(r.Config.StateDir).ResearchStatus(ctx, r.Learning, items[0].ID, r.learningAllowFunc())
	must(t, err)
	if status.StopReason != "policy_changed" || status.Spent.Requests != 0 {
		t.Fatal(status)
	}
}
