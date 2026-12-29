package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"q-agent/internal/learning"
	"q-agent/internal/platform"
	"q-agent/internal/state"
)

func TestLearningShareIndependentOfCompanion(t *testing.T) {
	r, _, p := fixture(t)
	r.Report = func(err error) { t.Error(err) }
	r.Learning = globalLearningRecallConfig()
	r.Learning.Enabled = true
	r.Learning.Permissions.IncludePrivateChats = true
	r.Learning.Permissions.AllowDomains = []string{"example.org"}
	r.Learning.Schedule.TimeZone = "Asia/Taipei"
	now := time.Date(2026, 11, 20, 4, 0, 0, 0, time.UTC)
	dm := input(1, 1, 0, 1, "private conversation")
	for _, m := range []platform.Message{dm, input(2, -10, 0, 1, "group"), input(3, 2, 0, 2, "unauthorized")} {
		if err := r.Store.RecordChat(m, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	sweep := func(at time.Time) {
		t.Helper()
		if err := r.sweepLearningShares(context.Background(), at); err != nil {
			t.Fatal(err)
		}
	}
	const uri = "https://history.example.org/regency"
	const quote = "藤原氏的關白制度，見古文書第二卷。"
	seed := func(at time.Time) { seedLearningRecall(t, r, at, uri, quote, "請說明關白制度") }
	seed(now.Add(-73 * time.Hour))
	r.Config.Learning.ShareEnabled = true
	sweep(now)
	seed(now.Add(-12 * time.Hour))
	r.Config.Proactive.Enabled = true
	r.Config.Learning.ShareEnabled = false
	sweep(now)
	r.Config.Learning.ShareEnabled = true
	sweep(now.Add(-3 * time.Hour))
	r.Learning.Isolation = learning.IsolationChat
	sweep(now)
	r.Learning.Isolation = learning.IsolationGlobal
	r.Learning.Permissions.BlockDomains = []string{"example.org"}
	sweep(now)
	r.Learning.Permissions.BlockDomains = nil
	if len(p.requests) != 0 {
		t.Fatal("ineligible share spent tokens")
	}
	r.Config.Proactive.Enabled = false
	sweep(now)
	if len(p.requests) != 1 {
		t.Fatalf("requests = %d", len(p.requests))
	}
	req := p.requests[0]
	if len(req.Tools) != 0 || len(req.Messages) != 2 || !req.Messages[1].Untrusted || !strings.Contains(req.Messages[1].Content, quote) || strings.Contains(req.Messages[1].Content, dm.Text) {
		t.Fatalf("unsafe request %+v", req)
	}
	reply, ok := r.Store.Pending()
	if !ok || reply.Route.ChatID != 1 || len(reply.Parts) != 1 || reply.Parts[0] != "answer\n\n"+uri {
		t.Fatalf("reply %+v", reply)
	}
	if err := r.Store.Delivered(reply.ID); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(r.Config.StateDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Store = store
	r.Config.Proactive.Enabled = true
	sweep(now.Add(24 * time.Hour))
	if len(p.requests) != 1 {
		t.Fatal("restart lost cooldown")
	}
	sweep(now.Add(72 * time.Hour))
	if len(p.requests) != 1 {
		t.Fatal("expired note resurfaced")
	}
	seed(now.Add(71 * time.Hour))
	sweep(now.Add(72 * time.Hour))
	if len(p.requests) != 1 {
		t.Fatal("repeated excerpt under new note ID")
	}
	seedLearningRecall(t, r, now.Add(71*time.Hour), uri, "關白制度，見古文書第三卷。", "請說明關白制度")
	sweep(now.Add(72 * time.Hour))
	if len(p.requests) != 2 {
		t.Fatal("new note blocked")
	}
	if runs, err := r.Store.CompanionRuns(dm.WorkspaceKey()); err != nil || len(runs) != 0 {
		t.Fatalf("companion runs %+v, %v", runs, err)
	}
}

func TestLearningShareStaysQuiet(t *testing.T) {
	for _, draft := range []string{"SILENT", "See https://unrelated.example", "A detail worth discussing?"} {
		t.Run(draft, func(t *testing.T) {
			r, p, chat := companionFixture(t)
			r.Report = func(err error) { t.Error(err) }
			r.Config.Learning.ShareEnabled = true
			r.Learning = globalLearningRecallConfig()
			r.Learning.Enabled = true
			r.Learning.Permissions.IncludePrivateChats = true
			r.Learning.Permissions.AllowDomains = []string{"example.org"}
			r.Learning.Schedule.TimeZone = "UTC"
			now := time.Now().UTC().AddDate(0, 0, 1).Truncate(24 * time.Hour).Add(12 * time.Hour)
			seedLearningRecall(t, r, now.Add(-time.Hour), "https://history.example.org/regency", "藤原氏的關白制度，見古文書第二卷。", "請說明關白制度")
			p.verdict = draft
			if strings.HasPrefix(draft, "A detail") {
				p.during = func() { must(t, r.Store.RecordChat(chat.WorkspaceRoute(), now)) }
			}
			must(t, r.sweepLearningShares(context.Background(), now))
			must(t, r.sweepLearningShares(context.Background(), now.Add(time.Hour)))
			if _, ok := r.Store.Pending(); ok || len(p.requests) != 1 {
				t.Fatal("unexpected share or retry")
			}
		})
	}
}

func TestLearningShareSchedulerLifecycle(t *testing.T) {
	r, _, _ := fixture(t)
	r.Config.Learning.ShareEnabled = true
	r.Learning = globalLearningRecallConfig()
	r.Learning.Enabled = true
	r.Learning.Permissions.IncludePrivateChats = true
	must(t, r.StartScheduler(context.Background()))
	done := make(chan struct{})
	go func() {
		r.Wait()
		r.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("learning loop blocked task completion or shutdown")
	}
}
