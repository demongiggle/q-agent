package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"q-agent/internal/learning"
	"q-agent/internal/platform"
)

type learningNight struct {
	Managed         []managedTopic `json:"managed,omitempty"`
	Window          string         `json:"window,omitempty"`
	FreshnessWindow string         `json:"freshness_window,omitempty"`
	DeferredWindow  string         `json:"deferred_window,omitempty"`
	DiscoveryWindow string         `json:"discovery_window,omitempty"`
	Automatic       bool           `json:"automatic,omitempty"`
	StagedPartition string         `json:"staged_partition,omitempty"`
	StagedQuery     string         `json:"staged_query,omitempty"`
	Pending         string         `json:"pending_run_id,omitempty"`
	Active          string         `json:"active_run_id,omitempty"`
}

func loadLearningNight(path string) (learningNight, error) {
	var night learningNight
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return night, nil
	}
	if err != nil {
		return night, err
	}
	defer f.Close()
	const limit = 4096 + maxManaged*256
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return night, err
	}
	if len(data) > limit || json.Unmarshal(data, &night) != nil ||
		(night.Pending != "" && !auditID.MatchString(night.Pending)) ||
		(night.Active != "" && !auditID.MatchString(night.Active)) ||
		(night.Automatic && night.Active == "") ||
		(night.StagedPartition != "" && (night.StagedQuery == "" || !learningScopeKey.MatchString(night.StagedPartition))) ||
		(night.StagedQuery != "" && (!night.Automatic || len(night.StagedQuery) > 512 ||
			night.Active != automaticResearchID("run", night.stagedKey(), night.StagedQuery))) {
		return learningNight{}, fmt.Errorf("invalid overnight learning queue")
	}
	if len(night.Managed) > maxManaged {
		return learningNight{}, learning.ErrDenied
	}
	for _, m := range night.Managed {
		if !learningScopeKey.MatchString(m.Chat) || !auditID.MatchString(m.ID) {
			return learningNight{}, learning.ErrDenied
		}
	}
	for _, date := range []string{night.Window, night.FreshnessWindow, night.DeferredWindow, night.DiscoveryWindow} {
		if _, err := time.Parse(time.DateOnly, date); date != "" && err != nil {
			return learningNight{}, fmt.Errorf("invalid overnight learning date")
		}
	}
	return night, nil
}

// ScheduleResearch explicitly approves an existing public run for overnight
// execution. The caller holds the learning-directory lock.
func (c *LearningCoordinator) ScheduleResearch(ctx context.Context, cfg learning.Config, id string, allow func(string) bool) error {
	if !cfg.Schedule.Enabled {
		return learning.ErrDenied
	}
	path := filepath.Join(filepath.Dir(c.dir), "night.json")
	night, err := loadLearningNight(path)
	if err != nil {
		return err
	}
	run, err := c.readAuthorizedResearch(ctx, cfg, id, allow)
	if err != nil {
		return err
	}
	if id == night.Pending || id == night.Active {
		return nil
	}
	if run.Run.State != learning.RunQueued {
		return learning.ErrDenied
	}
	if night.Pending != "" {
		prior, err := c.load(night.Pending)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil && !terminalLearningRun(prior.Run.State) {
			return fmt.Errorf("overnight learning queue already has a pending run")
		}
	}
	night.Pending = id
	return Atomic(path, night)
}

// RemoveScheduledResearch revokes unattended execution for the named run.
// Its checkpoint remains available for manual work.
func (c *LearningCoordinator) RemoveScheduledResearch(id string) error {
	if !auditID.MatchString(id) {
		return learning.ErrDenied
	}
	path := filepath.Join(filepath.Dir(c.dir), "night.json")
	night, err := loadLearningNight(path)
	if err != nil {
		return err
	}
	switch id {
	case night.Pending:
		night.Pending = ""
	case night.Active:
		night.clearActive()
	default:
		return nil
	}
	return Atomic(path, night)
}

// RunScheduledResearch admits at most one approved run per local window.
// The durable admission is saved before the worker can reach a provider.
// The caller holds the learning-directory lock across the operation.
func (c *LearningCoordinator) RunScheduledResearch(ctx context.Context, cfg learning.Config, window string, allow func(string) bool,
	search learning.SearchProvider, fetch learning.DocumentFetcher, reader learning.DocumentReader) error {
	return c.RunScheduledResearchWithDiscovery(ctx, cfg, window, allow, search, fetch, reader, nil)
}

func (night learningNight) stagedKey() string {
	if night.StagedPartition == "" {
		return "public"
	}
	return night.StagedPartition
}

func (night *learningNight) clearActive() {
	night.Active, night.Automatic, night.StagedQuery, night.StagedPartition = "", false, "", ""
}

// NightTopicDiscovery identifies which chats can supply or resume automatic research.
type NightTopicDiscovery struct {
	ManagedChats []platform.Message
	Eligible     []learning.Partition
	Queries      func(context.Context) (learning.Partition, []string, error)
}

// RunScheduledResearchWithDiscovery considers local topic discovery after any
// active or manually approved run. A nil discovery function disables it.
func (c *LearningCoordinator) RunScheduledResearchWithDiscovery(ctx context.Context, cfg learning.Config, window string, allow func(string) bool,
	search learning.SearchProvider, fetch learning.DocumentFetcher, reader learning.DocumentReader,
	discover *NightTopicDiscovery) error {
	if !cfg.Enabled || !cfg.Schedule.Enabled || window == "" {
		return nil
	}
	path := filepath.Join(filepath.Dir(c.dir), "night.json")
	night, err := loadLearningNight(path)
	if err != nil {
		return err
	}
	if night.Window > window || night.DeferredWindow >= window || (night.Active == "" && night.Window == window) {
		return nil
	}
	autoAllowed := func(key string) bool {
		if discover == nil || search == nil {
			return false
		}
		if cfg.Isolation == learning.IsolationGlobal {
			return key == "public"
		}
		return key != "public" && slices.ContainsFunc(discover.Eligible, func(p learning.Partition) bool {
			candidate, err := learningPartitionKey(p)
			return err == nil && candidate == key
		})
	}
	id := night.Active
	if id == "" {
		id = night.Pending
	}
	if id == "" && discover != nil && discover.Queries != nil && search != nil && allow != nil && night.DiscoveryWindow < window {
		night.DiscoveryWindow = window
		if err := Atomic(path, night); err != nil {
			return err
		}
		partition, queries, err := discover.Queries(ctx)
		if err != nil {
			return err
		}
		key, keyErr := learningPartitionKey(partition)
		if keyErr == nil && autoAllowed(key) {
			id, night.StagedQuery, err = c.selectDiscoveredResearch(ctx, cfg, key, queries, allow)
			if err != nil {
				return err
			}
		}
		if id != "" {
			if key != "public" {
				night.StagedPartition = key
			}
			night.Active, night.Window, night.Automatic = id, window, true
			if err := Atomic(path, night); err != nil {
				return err
			}
		}
	}
	if id == "" {
		if cfg.SourcePolicy == nil || cfg.SourcePolicy.RevalidateDays == 0 || fetch == nil || allow == nil || window <= night.FreshnessWindow {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		night.FreshnessWindow = window
		if err := Atomic(path, night); err != nil {
			return err
		}
		return c.revalidateLearningSource(ctx, cfg, allow, fetch)
	}
	if night.StagedQuery != "" && autoAllowed(night.stagedKey()) && validDiscoveredQuery(cfg, night.StagedQuery, allow) {
		// The query and its admission are durable before creating the run.
		// Retrying after either write reuses the same IDs.
		query := night.StagedQuery
		key := night.stagedKey()
		c.mu.Lock()
		err := c.createLocked(ctx, key, id, automaticResearchID("plan", key, query), query, 2)
		c.mu.Unlock()
		if err != nil {
			return err
		}
		night.StagedQuery, night.StagedPartition = "", ""
		if err := Atomic(path, night); err != nil {
			return err
		}
	}
	run, err := c.readAuthorizedResearch(ctx, cfg, id, allow)
	var policyAuditErr error
	if errors.Is(err, learning.ErrDenied) || (err == nil && (search == nil || !night.managedAllowed(id, run.PartitionKey, cfg, discover) || (night.Automatic && (night.StagedQuery != "" || !autoAllowed(run.PartitionKey))))) {
		record, loadErr := c.load(id)
		if loadErr != nil && !errors.Is(loadErr, os.ErrNotExist) {
			return loadErr
		}
		if loadErr == nil && !terminalLearningRun(record.Run.State) {
			if err := c.cancelResearch(ctx, id, "policy_changed"); err != nil && !errors.Is(err, ErrLearningCommitted) {
				return err
			}
			if cfg.TelemetryEnabled {
				current, err := c.load(id)
				if err == nil {
					_, err = c.exportRunEvents(ctx, current, true)
				}
				policyAuditErr = err
			}
		}
		err = learning.ErrDenied
	}
	if errors.Is(err, learning.ErrDenied) || errors.Is(err, os.ErrNotExist) {
		if night.Active != "" {
			night.clearActive()
		} else {
			night.Pending = ""
		}
		return errors.Join(policyAuditErr, Atomic(path, night))
	}
	if err != nil {
		return err
	}
	if run.Run.State == learning.RunPaused && !c.cancelRequested(id) {
		return nil
	}
	if terminalLearningRun(run.Run.State) && night.Active == "" {
		night.Pending = ""
		return Atomic(path, night)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if night.Active == "" || night.Window != window {
		if night.Active == "" {
			night.Pending = ""
		}
		night.Active, night.Window = id, window
		if err := Atomic(path, night); err != nil {
			return err
		}
	}
	result, workErr := c.workResearch(ctx, cfg, id, allow, search, fetch, reader, nil, false, true)
	if errors.Is(workErr, ErrLearningLeaseHeld) {
		return nil
	}
	cleanup := context.WithoutCancel(ctx)
	_, auditErr := c.ExportResearchAudit(cleanup, cfg, id, allow)
	if terminalLearningRun(result.State) {
		night.clearActive()
		return errors.Join(workErr, auditErr, Atomic(path, night))
	}
	if ctx.Err() != nil {
		night.DeferredWindow = window
		return errors.Join(workErr, auditErr, Atomic(path, night))
	}
	return errors.Join(workErr, auditErr)
}

func validDiscoveredQuery(cfg learning.Config, query string, allow func(string) bool) bool {
	return len(query) > 0 && len(query) <= 512 && !strings.ContainsAny(query, "@/\\") &&
		!strings.ContainsFunc(query, unicode.IsControl) && allow != nil && allow(query) &&
		!cfg.Permissions.Excludes(learning.ConversationTurn{Transcript: query}) &&
		strings.ContainsFunc(query, unicode.IsLetter)
}

func automaticResearchID(kind, partition, query string) string {
	key := strings.ToLower(strings.Join(strings.Fields(strings.TrimRight(query, "?？.。")), " "))
	if partition == "public" {
		// Preserve deduplication for existing global runs.
		return frontierResearchID(kind, "automatic", key)
	}
	return frontierResearchID(kind, "automatic:"+partition, key)
}

// selectDiscoveredResearch deduplicates within the destination partition.
func (c *LearningCoordinator) selectDiscoveredResearch(ctx context.Context, cfg learning.Config,
	key string, queries []string, allow func(string) bool) (id, query string, err error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	for _, query := range queries {
		query = strings.TrimSpace(query)
		if !validDiscoveredQuery(cfg, query, allow) {
			continue
		}
		id := automaticResearchID("run", key, query)
		if _, err := c.load(id); errors.Is(err, os.ErrNotExist) {
			return id, query, nil
		} else if err != nil {
			return "", "", err
		}
	}
	return "", "", nil
}
