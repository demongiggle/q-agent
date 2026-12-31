package state

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"q-agent/internal/learning"
)

const (
	maxQueuedTopicsPerPartition = 20
	maxVerifySourcesPerCall     = 4
	maxStatusTransitions        = 10
	maxVerifyFreshExcerptBytes  = 300
)

type LearningScheduleSummary struct {
	Enabled     bool   `json:"enabled"`
	Window      string `json:"window,omitempty"`
	Timezone    string `json:"timezone,omitempty"`
	IdleMinutes int    `json:"idle_minutes"`
}

type LearningBudgetView struct {
	Requests       int64 `json:"requests"`
	Documents      int64 `json:"documents"`
	Tokens         int64 `json:"tokens"`
	WallTimeMillis int64 `json:"wall_time_ms"`
}

type LearningBudgetSummary struct {
	PerQuestion LearningBudgetView `json:"per_question"`
	PerRun      LearningBudgetView `json:"per_run"`
	GlobalDaily LearningBudgetView `json:"global_daily"`
	TodaySpent  LearningBudgetView `json:"today_spent"`
}

type LearningTopicSummary struct {
	RunID         string            `json:"run_id"`
	Topic         string            `json:"topic"`
	State         learning.RunState `json:"state"`
	StopReason    string            `json:"stop_reason,omitempty"`
	CoverageScore float64           `json:"coverage_score,omitempty"`
	Draft         bool              `json:"draft,omitempty"`
	LeadOnly      bool              `json:"lead_only,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
	NoteID        string            `json:"note_id,omitempty"`
	ClaimID       string            `json:"claim_id,omitempty"`
	Scheduled     bool              `json:"scheduled,omitempty"`
}

type LearningTopicCreateResult struct {
	RunID             string                  `json:"run_id"`
	Topic             string                  `json:"topic"`
	State             learning.RunState       `json:"state"`
	StopReason        string                  `json:"stop_reason,omitempty"`
	Created           bool                    `json:"created"`
	Deduplicated      bool                    `json:"deduplicated"`
	ImmediateResearch bool                    `json:"immediate_research"`
	Schedule          LearningScheduleSummary `json:"schedule"`
	Budget            LearningBudgetSummary   `json:"budget"`
	Note              string                  `json:"note"`
}

type LearningTopicListResult struct {
	Items      []LearningTopicSummary  `json:"items"`
	Total      int                     `json:"total"`
	NextOffset int                     `json:"next_offset"`
	NotesCount int                     `json:"notes_count"`
	Schedule   LearningScheduleSummary `json:"schedule"`
	Budget     LearningBudgetSummary   `json:"budget"`
}

type LearningTopicStatusResult struct {
	RunID          string                     `json:"run_id,omitempty"`
	Topic          string                     `json:"topic,omitempty"`
	State          learning.RunState          `json:"state,omitempty"`
	StopReason     string                     `json:"stop_reason,omitempty"`
	ResumeState    learning.RunState          `json:"resume_state,omitempty"`
	CoverageScore  float64                    `json:"coverage_score,omitempty"`
	Draft          bool                       `json:"draft,omitempty"`
	LeadOnly       bool                       `json:"lead_only,omitempty"`
	SummaryStatus  string                     `json:"summary_status,omitempty"`
	InNightQueue   string                     `json:"in_night_queue,omitempty"`
	NoteID         string                     `json:"note_id,omitempty"`
	ClaimID        string                     `json:"claim_id,omitempty"`
	EvidenceCount  int                        `json:"evidence_count,omitempty"`
	CreatedAt      *time.Time                 `json:"created_at,omitempty"`
	UpdatedAt      *time.Time                 `json:"updated_at,omitempty"`
	StartedAt      *time.Time                 `json:"started_at,omitempty"`
	EndedAt        *time.Time                 `json:"ended_at,omitempty"`
	SpentBudget    *LearningBudgetView        `json:"spent_budget,omitempty"`
	Transitions    []LearningWorkerTransition `json:"transitions,omitempty"`
	Isolation      string                     `json:"isolation,omitempty"`
	Schedule       LearningScheduleSummary    `json:"schedule"`
	Budget         LearningBudgetSummary      `json:"budget"`
	AllowDomains   []string                   `json:"allow_domains,omitempty"`
	BlockDomains   []string                   `json:"block_domains,omitempty"`
	Counts         map[string]int             `json:"counts,omitempty"`
	ActiveRunID    string                     `json:"active_run_id,omitempty"`
	VisibleNotes   int                        `json:"visible_notes,omitempty"`
}

type LearningDeleteScope struct {
	TopicAction        string   `json:"topic_action"`
	QueuedWorkAction   string   `json:"queued_work_action"`
	ExistingNotes      string   `json:"existing_notes_action"`
	ExistingNoteIDs    []string `json:"existing_note_ids"`
	ExistingNotesCount int      `json:"existing_notes_count"`
}

type LearningTopicDeleteResult struct {
	Deleted          bool                `json:"deleted"`
	Preview          bool                `json:"preview"`
	RunID            string              `json:"run_id"`
	Topic            string              `json:"topic"`
	PreviousState    learning.RunState   `json:"previous_state"`
	NewState         learning.RunState   `json:"new_state"`
	RemovedFromQueue bool                `json:"removed_from_queue"`
	ArchivedNoteIDs  []string            `json:"archived_note_ids"`
	PreservedNoteIDs []string            `json:"preserved_note_ids"`
	Scope            LearningDeleteScope `json:"scope"`
	NextStep         string              `json:"next_step,omitempty"`
}

type LearningVerifySource struct {
	SourceID       string     `json:"source_id"`
	URI            string     `json:"uri"`
	Title          string     `json:"title,omitempty"`
	PublishedAt    *time.Time `json:"published_at,omitempty"`
	FetchedAt      time.Time  `json:"fetched_at"`
	LastVerifiedAt time.Time  `json:"last_verified_at"`
	CheckedAt      *time.Time `json:"checked_at,omitempty"`
	CheckResult    string     `json:"check_result"`
	PriorExcerpt   string     `json:"prior_excerpt,omitempty"`
	FreshExcerpt   string     `json:"fresh_excerpt,omitempty"`
}

type LearningVerifyEvidence struct {
	EvidenceID  string     `json:"evidence_id"`
	SourceID    string     `json:"source_id"`
	URI         string     `json:"uri,omitempty"`
	PublishedAt *time.Time `json:"published_at,omitempty"`
	FetchedAt   *time.Time `json:"fetched_at,omitempty"`
	Excerpt     string     `json:"excerpt"`
}

type LearningVerifyClaim struct {
	ClaimID            string                   `json:"claim_id"`
	Statement          string                   `json:"statement"`
	Status             string                   `json:"status"`
	Confidence         float64                  `json:"confidence"`
	Conflict           bool                     `json:"conflict"`
	ConflictNote       string                   `json:"conflict_note,omitempty"`
	SupportingEvidence []LearningVerifyEvidence `json:"supporting_evidence,omitempty"`
	RefutingEvidence   []LearningVerifyEvidence `json:"refuting_evidence,omitempty"`
}

type LearningVerifyResult struct {
	NoteID            string                 `json:"note_id,omitempty"`
	RunID             string                 `json:"run_id,omitempty"`
	Title             string                 `json:"title,omitempty"`
	VerifiedAt        time.Time              `json:"verified_at"`
	HasEvidence       bool                   `json:"has_evidence"`
	BudgetExhausted   bool                   `json:"budget_exhausted,omitempty"`
	StopReason        string                 `json:"stop_reason,omitempty"`
	ConflictsDetected bool                   `json:"conflicts_detected"`
	Sources           []LearningVerifySource `json:"sources"`
	Claims            []LearningVerifyClaim  `json:"claims,omitempty"`
	Note              string                 `json:"note,omitempty"`
}

func normalizeLearningTopic(query string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimRight(strings.TrimSpace(query), "?？.。!！")), " "))
}

func budgetView(b learning.Budget) LearningBudgetView {
	return LearningBudgetView{
		Requests:       b.Requests,
		Documents:      b.Documents,
		Tokens:         b.Tokens,
		WallTimeMillis: b.WallTimeMillis,
	}
}

func scheduleSummary(cfg learning.Config) LearningScheduleSummary {
	window := ""
	if cfg.Schedule.WindowStart != "" && cfg.Schedule.WindowEnd != "" {
		window = cfg.Schedule.WindowStart + "-" + cfg.Schedule.WindowEnd
	}
	return LearningScheduleSummary{
		Enabled:     cfg.Schedule.Enabled,
		Window:      window,
		Timezone:    cfg.Schedule.TimeZone,
		IdleMinutes: cfg.Schedule.IdleMinutes,
	}
}

func (c *LearningCoordinator) budgetSummary(cfg learning.Config, now time.Time) LearningBudgetSummary {
	var spent learning.Budget
	path := filepath.Join(filepath.Dir(c.dir), "quota.json")
	if quota, err := loadLearningQuota(path, now.UTC().Format(time.DateOnly)); err == nil {
		spent = quota.Spent
	}
	return LearningBudgetSummary{
		PerQuestion: budgetView(cfg.PerQuestion),
		PerRun:      budgetView(cfg.PerRun),
		GlobalDaily: budgetView(cfg.GlobalDaily),
		TodaySpent:  budgetView(spent),
	}
}

func (c *LearningCoordinator) loadPartitionRuns(partitionKey string) ([]storedLearningRun, error) {
	entries, err := os.ReadDir(c.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var runs []storedLearningRun
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !auditID.MatchString(id) {
			continue
		}
		rec, err := c.load(id)
		if err != nil {
			continue
		}
		if partitionKey != "" && rec.PartitionKey != partitionKey {
			continue
		}
		runs = append(runs, rec)
	}
	return runs, nil
}

// nextScheduledTopicRun returns the oldest eligible user-created queued topic
// run for overnight execution. It runs after explicit CLI night.Pending and
// before automatic conversation topic discovery.
func (c *LearningCoordinator) nextScheduledTopicRun(ctx context.Context, cfg learning.Config,
	partitionAllowed func(string) bool, allow func(string) bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	runs, err := c.loadPartitionRuns("")
	if err != nil {
		return "", err
	}
	var chosen *storedLearningRun
	for i := range runs {
		rec := &runs[i]
		if !rec.Scheduled || rec.DeletedAt != nil || rec.Run.State != learning.RunQueued {
			continue
		}
		if !partitionAllowed(rec.PartitionKey) {
			continue
		}
		if rec.Question == "" || !allow(rec.Question) || cfg.Permissions.Excludes(learning.ConversationTurn{Transcript: rec.Question}) {
			continue
		}
		if chosen == nil || rec.Run.CreatedAt.Before(chosen.Run.CreatedAt) ||
			(rec.Run.CreatedAt.Equal(chosen.Run.CreatedAt) && rec.Run.ID < chosen.Run.ID) {
			chosen = rec
		}
	}
	if chosen == nil {
		return "", nil
	}
	return chosen.Run.ID, nil
}

func (c *LearningCoordinator) findLinkedNoteIDs(snapshot learning.KnowledgeSnapshot, record storedLearningRun) []string {
	var claimIDs []string
	var evidenceIDs []string
	if cp := record.Run.Checkpoint; cp != nil {
		if cp.PublishedClaimID != "" {
			claimIDs = append(claimIDs, cp.PublishedClaimID)
		}
		if cp.ResearchClaim != nil && cp.ResearchClaim.ID != "" {
			claimIDs = append(claimIDs, cp.ResearchClaim.ID)
		}
		if cp.ResearchEvidence != nil && cp.ResearchEvidence.ID != "" {
			evidenceIDs = append(evidenceIDs, cp.ResearchEvidence.ID)
		}
		for _, ref := range cp.ResearchReferences {
			if ref.Evidence != nil && ref.Evidence.ID != "" {
				evidenceIDs = append(evidenceIDs, ref.Evidence.ID)
			}
		}
	}
	normQ := normalizeLearningTopic(record.Question)
	var ids []string
	for _, note := range snapshot.Notes {
		if note.ArchivedAt != nil {
			continue
		}
		matched := false
		if normQ != "" && normalizeLearningTopic(note.Title) == normQ {
			matched = true
		}
		if !matched {
			for _, cid := range claimIDs {
				if slices.Contains(note.ClaimIDs, cid) {
					matched = true
					break
				}
			}
		}
		if !matched {
			for _, eid := range evidenceIDs {
				if slices.Contains(note.EvidenceIDs, eid) {
					matched = true
					break
				}
			}
		}
		if matched {
			ids = append(ids, note.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

func runVisible(cfg learning.Config, rec storedLearningRun, allow func(string) bool) bool {
	return rec.DeletedAt == nil && rec.Question != "" && allow(rec.Question) &&
		!cfg.Permissions.Excludes(learning.ConversationTurn{Transcript: rec.Question})
}

func matchesRunStateFilter(state learning.RunState, filter string) bool {
	switch filter {
	case "", "all":
		return true
	case "queued":
		return state == learning.RunQueued
	case "active":
		return state == learning.RunPlanned || state == learning.RunRunning ||
			state == learning.RunValidating || state == learning.RunCommitting || state == learning.RunPaused
	case "completed":
		return state == learning.RunCompleted
	case "stopped":
		return state == learning.RunFailed || state == learning.RunCancelled ||
			state == learning.RunBudgetExhausted || state == learning.RunUnresolved
	default:
		return false
	}
}

// CreateLearningTopic validates, deduplicates, and queues a standalone public
// topic in the caller's partition without running immediate research.
func (c *LearningCoordinator) CreateLearningTopic(ctx context.Context, cfg learning.Config, partition learning.Partition,
	topic string, allow func(string) bool) (LearningTopicCreateResult, error) {
	var empty LearningTopicCreateResult
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if !cfg.Enabled || allow == nil {
		return empty, learning.ErrDenied
	}
	key, err := learningPartitionKey(partition)
	if err != nil {
		return empty, err
	}
	topic = strings.TrimSpace(topic)
	if len(topic) == 0 || len(topic) > 512 || !strings.ContainsFunc(topic, unicode.IsLetter) ||
		strings.ContainsAny(topic, "@/\\") || strings.ContainsFunc(topic, unicode.IsControl) {
		return empty, fmt.Errorf("topic must be 1-512 characters of plain public text without paths, emails, or control characters")
	}
	if !allow(topic) || cfg.Permissions.Excludes(learning.ConversationTurn{Transcript: topic}) {
		return empty, learning.ErrDenied
	}
	norm := normalizeLearningTopic(topic)
	if norm == "" {
		return empty, fmt.Errorf("topic must contain searchable text")
	}
	unlock, err := Lock(filepath.Dir(c.dir))
	if err != nil {
		return empty, err
	}
	defer unlock()
	now := c.now().UTC()
	runs, err := c.loadPartitionRuns(key)
	if err != nil {
		return empty, err
	}
	queuedCount := 0
	var existing *storedLearningRun
	for i := range runs {
		rec := &runs[i]
		if rec.DeletedAt != nil {
			continue
		}
		if rec.Run.State == learning.RunQueued {
			queuedCount++
		}
		if normalizeLearningTopic(rec.Question) == norm && rec.Run.State != learning.RunCancelled {
			if existing == nil || rec.Run.UpdatedAt.After(existing.Run.UpdatedAt) {
				existing = rec
			}
		}
	}
	sched := scheduleSummary(cfg)
	budget := c.budgetSummary(cfg, now)
	if existing != nil {
		note := fmt.Sprintf("Matching topic already exists (state: %s). No duplicate was created and no immediate research was started.", existing.Run.State)
		if existing.Run.State == learning.RunCompleted {
			note = "Matching topic already completed research. Use learning_recall to read saved notes or learning_verify to re-check sources."
		}
		return LearningTopicCreateResult{
			RunID:             existing.Run.ID,
			Topic:             existing.Question,
			State:             existing.Run.State,
			StopReason:        existing.Run.StopReason,
			Created:           false,
			Deduplicated:      true,
			ImmediateResearch: false,
			Schedule:          sched,
			Budget:            budget,
			Note:              note,
		}, nil
	}
	if queuedCount >= maxQueuedTopicsPerPartition {
		return empty, fmt.Errorf("too many queued learning topics in this chat (limit %d)", maxQueuedTopicsPerPartition)
	}
	runID := rand.Text()
	planID := rand.Text()
	c.mu.Lock()
	err = c.save(storedLearningRun{
		PartitionKey: key,
		Question:     topic,
		SourceTarget: 2,
		Scheduled:    true,
		Version:      1,
		Run: learning.Run{
			Record: learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: now, UpdatedAt: now},
			ID:     runID,
			PlanID: planID,
			State:  learning.RunQueued,
		},
	})
	c.mu.Unlock()
	if err != nil {
		return empty, err
	}
	note := "Queued for the scheduled overnight learning window; no immediate research was started."
	if !cfg.Schedule.Enabled {
		note = "Topic saved as queued, but automatic overnight learning schedule is currently disabled; no immediate research was started."
	}
	return LearningTopicCreateResult{
		RunID:             runID,
		Topic:             topic,
		State:             learning.RunQueued,
		Created:           true,
		Deduplicated:      false,
		ImmediateResearch: false,
		Schedule:          sched,
		Budget:            budget,
		Note:              note,
	}, nil
}

// ListLearningTopics returns paginated topics/runs visible in the caller's partition.
func (c *LearningCoordinator) ListLearningTopics(ctx context.Context, cfg learning.Config, partition learning.Partition,
	filterState string, limit, offset int, allow func(string) bool) (LearningTopicListResult, error) {
	var empty LearningTopicListResult
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if !cfg.Enabled || allow == nil {
		return empty, learning.ErrDenied
	}
	if filterState == "" {
		filterState = "all"
	}
	switch filterState {
	case "all", "queued", "active", "completed", "stopped":
	default:
		return empty, fmt.Errorf("state must be all, queued, active, completed, or stopped")
	}
	if limit < 1 || limit > 20 || offset < 0 {
		return empty, fmt.Errorf("limit must be 1-20 and offset non-negative")
	}
	key, err := learningPartitionKey(partition)
	if err != nil {
		return empty, err
	}
	runs, err := c.loadPartitionRuns(key)
	if err != nil {
		return empty, err
	}
	view, err := c.repo.recallView(ctx, cfg, partition, allow, learning.RecallQuery{Recent: true}, "")
	if err != nil {
		return empty, err
	}
	var filtered []storedLearningRun
	for _, rec := range runs {
		if !runVisible(cfg, rec, allow) || !matchesRunStateFilter(rec.Run.State, filterState) {
			continue
		}
		filtered = append(filtered, rec)
	}
	slices.SortFunc(filtered, func(a, b storedLearningRun) int {
		return cmp.Or(b.Run.UpdatedAt.Compare(a.Run.UpdatedAt), b.Run.CreatedAt.Compare(a.Run.CreatedAt), cmp.Compare(a.Run.ID, b.Run.ID))
	})
	total := len(filtered)
	start := min(offset, total)
	end := min(start+limit, total)
	items := make([]LearningTopicSummary, 0, end-start)
	for _, rec := range filtered[start:end] {
		wr := researchWorkerResult(rec)
		noteIDs := c.findLinkedNoteIDs(view.current, rec)
		noteID := ""
		if len(noteIDs) > 0 {
			noteID = noteIDs[0]
		}
		items = append(items, LearningTopicSummary{
			RunID:         rec.Run.ID,
			Topic:         rec.Question,
			State:         rec.Run.State,
			StopReason:    rec.Run.StopReason,
			CoverageScore: rec.Run.CoverageScore,
			Draft:         wr.Draft,
			LeadOnly:      wr.LeadOnly,
			CreatedAt:     rec.Run.CreatedAt,
			UpdatedAt:     rec.Run.UpdatedAt,
			NoteID:        noteID,
			ClaimID:       wr.ClaimID,
			Scheduled:     rec.Scheduled,
		})
	}
	nextOffset := -1
	if end < total {
		nextOffset = end
	}
	now := c.now().UTC()
	return LearningTopicListResult{
		Items:      items,
		Total:      total,
		NextOffset: nextOffset,
		NotesCount: len(view.notes),
		Schedule:   scheduleSummary(cfg),
		Budget:     c.budgetSummary(cfg, now),
	}, nil
}

// LearningTopicStatus inspects either one topic/run (enforcing partition
// isolation) or the caller partition's overall learning progress and budgets.
func (c *LearningCoordinator) LearningTopicStatus(ctx context.Context, cfg learning.Config, partition learning.Partition,
	runID string, allow func(string) bool) (LearningTopicStatusResult, error) {
	var empty LearningTopicStatusResult
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if !cfg.Enabled || allow == nil {
		return empty, learning.ErrDenied
	}
	key, err := learningPartitionKey(partition)
	if err != nil {
		return empty, err
	}
	now := c.now().UTC()
	night, err := loadLearningNight(filepath.Join(filepath.Dir(c.dir), "night.json"))
	if err != nil {
		return empty, err
	}
	view, err := c.repo.recallView(ctx, cfg, partition, allow, learning.RecallQuery{Recent: true}, "")
	if err != nil {
		return empty, err
	}
	sched := scheduleSummary(cfg)
	budget := c.budgetSummary(cfg, now)
	if runID == "" {
		runs, err := c.loadPartitionRuns(key)
		if err != nil {
			return empty, err
		}
		counts := map[string]int{"queued": 0, "active": 0, "completed": 0, "stopped": 0, "total": 0}
		activeID := ""
		for _, rec := range runs {
			if !runVisible(cfg, rec, allow) {
				continue
			}
			counts["total"]++
			switch {
			case matchesRunStateFilter(rec.Run.State, "queued"):
				counts["queued"]++
			case matchesRunStateFilter(rec.Run.State, "active"):
				counts["active"]++
			case matchesRunStateFilter(rec.Run.State, "completed"):
				counts["completed"]++
			default:
				counts["stopped"]++
			}
			if rec.Run.ID == night.Active {
				activeID = rec.Run.ID
			}
		}
		iso := cfg.Isolation
		if iso == "" {
			iso = learning.IsolationChat
		}
		return LearningTopicStatusResult{
			Isolation:    iso,
			Schedule:     sched,
			Budget:       budget,
			AllowDomains: slices.Clone(cfg.Permissions.AllowDomains),
			BlockDomains: slices.Clone(cfg.Permissions.BlockDomains),
			Counts:       counts,
			ActiveRunID:  activeID,
			VisibleNotes: len(view.notes),
		}, nil
	}
	if !auditID.MatchString(runID) {
		return empty, learning.ErrDenied
	}
	rec, err := c.load(runID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return empty, learning.ErrDenied
		}
		return empty, err
	}
	if rec.PartitionKey != key || !runVisible(cfg, rec, allow) {
		return empty, learning.ErrDenied
	}
	wr := researchWorkerResult(rec)
	transitions := wr.Transitions
	if len(transitions) > maxStatusTransitions {
		transitions = transitions[len(transitions)-maxStatusTransitions:]
	}
	queueState := "none"
	switch {
	case night.Active == rec.Run.ID:
		queueState = "active"
	case night.Pending == rec.Run.ID:
		queueState = "pending"
	case rec.Scheduled && rec.Run.State == learning.RunQueued:
		queueState = "queued"
	}
	noteIDs := c.findLinkedNoteIDs(view.current, rec)
	noteID := ""
	if len(noteIDs) > 0 {
		noteID = noteIDs[0]
	}
	createdAt := rec.Run.CreatedAt
	updatedAt := rec.Run.UpdatedAt
	spent := budgetView(rec.Run.Spent)
	return LearningTopicStatusResult{
		RunID:         rec.Run.ID,
		Topic:         rec.Question,
		State:         rec.Run.State,
		StopReason:    rec.Run.StopReason,
		ResumeState:   rec.ResumeState,
		CoverageScore: rec.Run.CoverageScore,
		Draft:         wr.Draft,
		LeadOnly:      wr.LeadOnly,
		SummaryStatus: wr.SummaryStatus,
		InNightQueue:  queueState,
		NoteID:        noteID,
		ClaimID:       wr.ClaimID,
		EvidenceCount: len(wr.EvidenceIDs),
		CreatedAt:     &createdAt,
		UpdatedAt:     &updatedAt,
		StartedAt:     rec.Run.StartedAt,
		EndedAt:       rec.Run.EndedAt,
		SpentBudget:   &spent,
		Transitions:   transitions,
		Schedule:      sched,
		Budget:        budget,
	}, nil
}

func buildDeleteScope(rec storedLearningRun, night learningNight, noteIDs []string, archiveNotes bool) LearningDeleteScope {
	topicAction := "mark topic as deleted and remove it from the active topic list"
	if !terminalLearningRun(rec.Run.State) {
		topicAction = "cancel active/queued topic run and remove it from the active topic list"
	}
	queueAction := "no pending overnight job for this topic"
	switch {
	case night.Active == rec.Run.ID:
		queueAction = "remove active overnight job from queue and request cancellation"
	case night.Pending == rec.Run.ID:
		queueAction = "remove pending overnight job from queue"
	case rec.Scheduled && rec.Run.State == learning.RunQueued:
		queueAction = "remove queued topic from scheduled overnight queue so it will not run"
	}
	notesAction := "no existing saved notes linked to this topic"
	if len(noteIDs) > 0 {
		if archiveNotes {
			notesAction = fmt.Sprintf("archive %d existing saved note(s) in this chat so they are excluded from recall", len(noteIDs))
		} else {
			notesAction = fmt.Sprintf("keep %d existing saved note(s) intact (pass archive_notes:true to archive them)", len(noteIDs))
		}
	}
	if noteIDs == nil {
		noteIDs = []string{}
	}
	return LearningDeleteScope{
		TopicAction:        topicAction,
		QueuedWorkAction:   queueAction,
		ExistingNotes:      notesAction,
		ExistingNoteIDs:    noteIDs,
		ExistingNotesCount: len(noteIDs),
	}
}

// DeleteLearningTopic previews (confirm=false) or applies (confirm=true)
// deletion of a topic/run in the caller's partition, reporting exact scope for
// the topic, queued work, and existing saved notes.
func (c *LearningCoordinator) DeleteLearningTopic(ctx context.Context, cfg learning.Config, partition learning.Partition,
	runID string, archiveNotes, confirm bool, allow func(string) bool) (LearningTopicDeleteResult, error) {
	var empty LearningTopicDeleteResult
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if !cfg.Enabled || allow == nil || !auditID.MatchString(runID) {
		return empty, learning.ErrDenied
	}
	key, err := learningPartitionKey(partition)
	if err != nil {
		return empty, err
	}
	if !confirm {
		rec, err := c.load(runID)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return empty, learning.ErrDenied
			}
			return empty, err
		}
		if rec.PartitionKey != key || !runVisible(cfg, rec, allow) {
			return empty, learning.ErrDenied
		}
		night, err := loadLearningNight(filepath.Join(filepath.Dir(c.dir), "night.json"))
		if err != nil {
			return empty, err
		}
		view, err := c.repo.recallView(ctx, cfg, partition, allow, learning.RecallQuery{Recent: true}, "")
		if err != nil {
			return empty, err
		}
		noteIDs := c.findLinkedNoteIDs(view.current, rec)
		scope := buildDeleteScope(rec, night, noteIDs, archiveNotes)
		return LearningTopicDeleteResult{
			Deleted:          false,
			Preview:          true,
			RunID:            rec.Run.ID,
			Topic:            rec.Question,
			PreviousState:    rec.Run.State,
			NewState:         rec.Run.State,
			ArchivedNoteIDs:  []string{},
			PreservedNoteIDs: noteIDs,
			Scope:            scope,
			NextStep:         "Explain this scope (topic, queued work, and existing notes) to the user, then call learning_delete with confirm:true to execute.",
		}, nil
	}

	unlock, err := Lock(filepath.Dir(c.dir))
	if err != nil {
		return empty, err
	}
	defer unlock()
	rec, err := c.load(runID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return empty, learning.ErrDenied
		}
		return empty, err
	}
	if rec.PartitionKey != key || !runVisible(cfg, rec, allow) {
		return empty, learning.ErrDenied
	}
	nightPath := filepath.Join(filepath.Dir(c.dir), "night.json")
	night, err := loadLearningNight(nightPath)
	if err != nil {
		return empty, err
	}
	view, err := c.repo.recallView(ctx, cfg, partition, allow, learning.RecallQuery{Recent: true}, "")
	if err != nil {
		return empty, err
	}
	noteIDs := c.findLinkedNoteIDs(view.current, rec)
	scope := buildDeleteScope(rec, night, noteIDs, archiveNotes)
	prevState := rec.Run.State

	removedFromQueue := false
	if night.Pending == runID || night.Active == runID {
		if err := c.RemoveScheduledResearch(runID); err != nil {
			return empty, err
		}
		removedFromQueue = true
	} else if rec.Scheduled && rec.Run.State == learning.RunQueued {
		removedFromQueue = true
	}

	if !terminalLearningRun(rec.Run.State) {
		if err := c.cancelResearch(ctx, runID, "deleted_by_user"); err != nil && !errors.Is(err, ErrLearningCommitted) {
			return empty, err
		}
	}
	now := c.now().UTC()
	c.mu.Lock()
	updated, loadErr := c.load(runID)
	if loadErr == nil {
		updated.Scheduled = false
		updated.DeletedAt = &now
		updated.Version++
		loadErr = c.save(updated)
	}
	c.mu.Unlock()
	if loadErr != nil {
		return empty, loadErr
	}

	archived := []string{}
	preserved := []string{}
	if archiveNotes {
		for _, noteID := range noteIDs {
			if _, err := c.repo.setLearningNoteArchivedInPartition(ctx, cfg, key, noteID, true, allow, now); err != nil {
				return empty, err
			}
			archived = append(archived, noteID)
		}
	} else {
		preserved = append(preserved, noteIDs...)
	}
	return LearningTopicDeleteResult{
		Deleted:          true,
		Preview:          false,
		RunID:            runID,
		Topic:            rec.Question,
		PreviousState:    prevState,
		NewState:         updated.Run.State,
		RemovedFromQueue: removedFromQueue,
		ArchivedNoteIDs:  archived,
		PreservedNoteIDs: preserved,
		Scope:            scope,
	}, nil
}

func (r *LearningRepository) setLearningNoteArchivedInPartition(ctx context.Context, cfg learning.Config, key, id string,
	archive bool, allow func(string) bool, now time.Time) (learning.Note, error) {
	var empty learning.Note
	id = strings.TrimPrefix(id, "note:")
	if !cfg.Enabled || allow == nil || !auditID.MatchString(id) {
		return empty, learning.ErrDenied
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	data, err := r.load(key)
	if err != nil {
		return empty, err
	}
	view := publicRecallView(data.Snapshot, cfg, allow, learning.RecallQuery{}, id, false, false)
	visible, ok := view.notes[id]
	if !ok {
		return empty, learning.ErrDenied
	}
	if (visible.ArchivedAt != nil) == archive {
		return visible, nil
	}
	next := data.Snapshot
	index := slices.IndexFunc(next.Notes, func(note learning.Note) bool { return note.ID == id })
	note := next.Notes[index]
	if note.Revision == math.MaxUint64 {
		return empty, learning.ErrVersionConflict
	}
	now = maxTime(note.UpdatedAt, now.UTC())
	reason := "User restored learning note"
	note.ArchivedAt = nil
	if archive {
		note.ArchivedAt = &now
		reason = "User archived learning note"
	}
	note.UpdatedAt = now
	note.Revision++
	next.Notes = slices.Clone(next.Notes)
	next.Notes[index] = note
	next.Revisions = append(next.Revisions, learning.RevisionEvent{
		Record: learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: now, UpdatedAt: now},
		ID:     rand.Text(), EntityType: "note", EntityID: id, OldRevision: note.Revision - 1,
		NewRevision: note.Revision, Reason: reason, OccurredAt: now, EvidenceIDs: note.EvidenceIDs,
	})
	next.Version++
	if key == "public" {
		if err := r.savePublicKnowledge(ctx, data, next); err != nil {
			return empty, err
		}
	} else {
		data.Snapshot = next
		if err := r.saveLearningPartition(ctx, key, data); err != nil {
			return empty, err
		}
	}
	visible.ArchivedAt, visible.Revision, visible.UpdatedAt = note.ArchivedAt, note.Revision, note.UpdatedAt
	return visible, nil
}

// VerifyLearningEvidence re-verifies cited sources for a saved note or topic
// run inside the caller's partition, enforcing domain/source policy and daily
// and per-question budgets while preserving prior sources, dates, and
// conflicting evidence.
func (c *LearningCoordinator) VerifyLearningEvidence(ctx context.Context, cfg learning.Config, partition learning.Partition,
	noteID, runID string, allow func(string) bool, fetch learning.DocumentFetcher) (LearningVerifyResult, error) {
	var empty LearningVerifyResult
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if !cfg.Enabled || allow == nil || fetch == nil {
		return empty, learning.ErrDenied
	}
	noteID = strings.TrimPrefix(strings.TrimSpace(noteID), "note:")
	runID = strings.TrimSpace(runID)
	if (noteID == "" && runID == "") || (noteID != "" && runID != "") {
		return empty, fmt.Errorf("provide either note_id or run_id, not both")
	}
	if noteID != "" && !auditID.MatchString(noteID) {
		return empty, learning.ErrDenied
	}
	if runID != "" && !auditID.MatchString(runID) {
		return empty, learning.ErrDenied
	}
	key, err := learningPartitionKey(partition)
	if err != nil {
		return empty, err
	}
	unlock, err := Lock(filepath.Dir(c.dir))
	if err != nil {
		return empty, err
	}
	defer unlock()

	now := c.now().UTC()
	data, err := c.repo.load(key)
	if err != nil {
		return empty, err
	}
	safeText := func(s string) bool {
		return allow(s) && !cfg.Permissions.Excludes(learning.ConversationTurn{Transcript: s})
	}

	var targetNote *learning.Note
	if runID != "" {
		rec, err := c.load(runID)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return empty, learning.ErrDenied
			}
			return empty, err
		}
		if rec.PartitionKey != key || !runVisible(cfg, rec, allow) {
			return empty, learning.ErrDenied
		}
		linked := c.findLinkedNoteIDs(data.Snapshot, rec)
		if len(linked) == 0 {
			return LearningVerifyResult{
				RunID:       runID,
				Title:       rec.Question,
				VerifiedAt:  now,
				HasEvidence: false,
				Sources:     []LearningVerifySource{},
				Note:        fmt.Sprintf("Topic run %s (state: %s) has no saved notes with cited sources to verify yet.", runID, rec.Run.State),
			}, nil
		}
		noteID = linked[0]
	}

	for i := range data.Snapshot.Notes {
		if data.Snapshot.Notes[i].ID == noteID && data.Snapshot.Notes[i].ArchivedAt == nil {
			n := data.Snapshot.Notes[i]
			targetNote = &n
			break
		}
	}
	if targetNote == nil || !safeText(targetNote.Title) || !safeText(targetNote.Summary) {
		return empty, learning.ErrDenied
	}

	sourcesByID := make(map[string]learning.Source, len(data.Snapshot.Sources))
	for _, s := range data.Snapshot.Sources {
		sourcesByID[s.ID] = s
	}
	evidenceByID := make(map[string]learning.Evidence, len(data.Snapshot.Evidence))
	evidenceBySource := make(map[string]learning.Evidence, len(data.Snapshot.Evidence))
	for _, e := range data.Snapshot.Evidence {
		evidenceByID[e.ID] = e
		if _, ok := evidenceBySource[e.SourceID]; !ok {
			evidenceBySource[e.SourceID] = e
		}
	}
	claimsByID := make(map[string]learning.Claim, len(data.Snapshot.Claims))
	for _, cl := range data.Snapshot.Claims {
		claimsByID[cl.ID] = cl
	}

	// Collect all source IDs referenced by the note and its claims (preserving
	// both supporting and refuting evidence sources).
	sourceIDSet := make(map[string]bool)
	var orderedSourceIDs []string
	addSourceID := func(id string) {
		if id != "" && !sourceIDSet[id] {
			sourceIDSet[id] = true
			orderedSourceIDs = append(orderedSourceIDs, id)
		}
	}
	for _, sid := range targetNote.SourceIDs {
		addSourceID(sid)
	}
	for _, cid := range targetNote.ClaimIDs {
		if cl, ok := claimsByID[cid]; ok {
			for _, link := range cl.Evidence {
				if ev, ok := evidenceByID[link.EvidenceID]; ok {
					addSourceID(ev.SourceID)
				}
			}
		}
	}

	quotaPath := filepath.Join(filepath.Dir(c.dir), "quota.json")
	quotaKey := "verify:" + targetNote.ID
	wait := time.Duration(min(int64(10_000), cfg.PerQuestion.WallTimeMillis)) * time.Millisecond
	charge := learning.Budget{Requests: researchFetchRequests, Documents: 1, WallTimeMillis: wait.Milliseconds()}

	result := LearningVerifyResult{
		NoteID:      targetNote.ID,
		RunID:       runID,
		Title:       targetNote.Title,
		VerifiedAt:  now,
		HasEvidence: len(orderedSourceIDs) > 0,
		Sources:     make([]LearningVerifySource, 0, len(orderedSourceIDs)),
	}

	checkedCount := 0
	for _, sid := range orderedSourceIDs {
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		src, ok := sourcesByID[sid]
		if !ok {
			continue
		}
		if !safeText(src.CanonicalURI) || !safeText(src.Title) || !safeText(src.Publisher) {
			return empty, learning.ErrDenied
		}
		priorExcerpt := ""
		if ev, ok := evidenceBySource[sid]; ok && safeText(ev.ExcerptOrSummary) {
			priorExcerpt = UTF8Prefix(ev.ExcerptOrSummary, maxVerifyFreshExcerptBytes)
		}
		vs := LearningVerifySource{
			SourceID:       src.ID,
			URI:            src.CanonicalURI,
			Title:          src.Title,
			PublishedAt:    src.PublishedAt,
			FetchedAt:      src.FetchedAt,
			LastVerifiedAt: src.LastVerifiedAt(),
			PriorExcerpt:   priorExcerpt,
		}

		// Respect current domain/source policy before fetching.
		if !cfg.Permissions.ResearchURI(src.CanonicalURI) {
			vs.CheckResult = "blocked_by_policy"
			result.Sources = append(result.Sources, vs)
			continue
		}
		if checkedCount >= maxVerifySourcesPerCall || result.BudgetExhausted {
			vs.CheckResult = "skipped_budget"
			result.Sources = append(result.Sources, vs)
			continue
		}
		quota, err := loadLearningQuota(quotaPath, now.Format(time.DateOnly))
		if err != nil {
			return empty, err
		}
		deadline := now.Add(wait)
		if deadline.Format(time.DateOnly) != quota.Date || !quota.reserve(quotaKey, charge, cfg) {
			result.BudgetExhausted = true
			result.StopReason = "budget_exhausted"
			vs.CheckResult = "skipped_budget"
			result.Sources = append(result.Sources, vs)
			continue
		}
		if err := quota.save(quotaPath); err != nil {
			return empty, err
		}
		checkedCount++

		callCtx, cancel := context.WithTimeout(ctx, wait)
		doc, usage, fetchErr := fetch.Fetch(callCtx, src.CanonicalURI, learningDocumentLimit)
		cancel()
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		checkStatus := "inconclusive"
		if _, ok := (learning.Budget{}).Reserve(usage, charge); ok {
			switch {
			case errors.Is(fetchErr, learning.ErrSourceGone):
				checkStatus = "gone"
			case errors.Is(fetchErr, learning.ErrSourceWithdrawn):
				checkStatus = "withdrawn"
			case fetchErr == nil && doc.Source.CanonicalURI == src.CanonicalURI && len(doc.Body) > 0 && len(doc.Body) <= learningDocumentLimit:
				sum := sha256.Sum256(doc.Body)
				switch {
				case hex.EncodeToString(sum[:]) != src.ContentHash:
					checkStatus = "changed"
					snippet := strings.Join(strings.Fields(string(doc.Body)), " ")
					snippet = UTF8Prefix(snippet, maxVerifyFreshExcerptBytes)
					if snippet != "" && safeText(snippet) {
						vs.FreshExcerpt = snippet
					}
					result.ConflictsDetected = true
				case !cfg.SourcePolicy.Accepts(doc.Source, now):
					checkStatus = "aged"
				default:
					checkStatus = "unchanged"
				}
			}
		}
		checkedAt := c.now().UTC()
		if err := c.repo.recordSourceCheckInPartition(ctx, key, data, src, checkStatus, checkedAt); err != nil {
			return empty, err
		}
		// Reload latest snapshot version for subsequent source updates and claim view.
		data, err = c.repo.load(key)
		if err != nil {
			return empty, err
		}
		vs.CheckedAt = &checkedAt
		vs.CheckResult = checkStatus
		if checkStatus == "unchanged" {
			vs.LastVerifiedAt = checkedAt
		}
		result.Sources = append(result.Sources, vs)
	}

	// Rebuild claim summary from updated snapshot, preserving every supporting
	// and refuting evidence link along with its source URL and dates.
	updatedSources := make(map[string]learning.Source, len(data.Snapshot.Sources))
	for _, s := range data.Snapshot.Sources {
		updatedSources[s.ID] = s
	}
	updatedClaims := make(map[string]learning.Claim, len(data.Snapshot.Claims))
	for _, cl := range data.Snapshot.Claims {
		updatedClaims[cl.ID] = cl
	}
	for _, cid := range targetNote.ClaimIDs {
		cl, ok := updatedClaims[cid]
		if !ok || !claimTextsAllowed(cfg, allow, cl) {
			continue
		}
		vc := LearningVerifyClaim{
			ClaimID:    cl.ID,
			Statement:  strings.TrimSpace(cl.Subject + " " + cl.Predicate + " " + cl.Object),
			Status:     cl.Status,
			Confidence: cl.Confidence,
		}
		for _, link := range cl.Evidence {
			ev, ok := evidenceByID[link.EvidenceID]
			if !ok || !safeText(ev.ExcerptOrSummary) {
				continue
			}
			src, hasSrc := updatedSources[ev.SourceID]
			if !hasSrc || !safeText(src.CanonicalURI) {
				continue
			}
			fetchedAt := src.FetchedAt
			ve := LearningVerifyEvidence{
				EvidenceID:  ev.ID,
				SourceID:    ev.SourceID,
				URI:         src.CanonicalURI,
				PublishedAt: src.PublishedAt,
				FetchedAt:   &fetchedAt,
				Excerpt:     UTF8Prefix(ev.ExcerptOrSummary, maxVerifyFreshExcerptBytes),
			}
			switch link.Relation {
			case "refutes":
				vc.RefutingEvidence = append(vc.RefutingEvidence, ve)
			default:
				vc.SupportingEvidence = append(vc.SupportingEvidence, ve)
			}
		}
		if cl.Status == "disputed" || cl.Qualifiers[conflictQualifier] != "" ||
			(len(vc.SupportingEvidence) > 0 && len(vc.RefutingEvidence) > 0) {
			vc.Conflict = true
			vc.ConflictNote = cl.Qualifiers[conflictQualifier]
			if vc.ConflictNote == "" {
				vc.ConflictNote = "Conflicting supporting and refuting evidence preserved"
			}
			result.ConflictsDetected = true
		}
		result.Claims = append(result.Claims, vc)
	}
	if result.ConflictsDetected {
		result.Note = "Conflicting or changed evidence detected; original sources, dates, and opposing evidence have been preserved."
	} else if result.BudgetExhausted {
		result.Note = "Verification stopped early due to learning budget limits; checked sources and prior evidence have been preserved."
	} else {
		result.Note = "Verification completed; original sources and dates have been preserved."
	}
	return result, nil
}
