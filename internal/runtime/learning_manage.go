package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"q-agent/internal/learning"
	"q-agent/internal/llm"
	"q-agent/internal/localtools"
	"q-agent/internal/platform"
	"q-agent/internal/state"
)

// Learning management tool names owned by learningTools. The MCP wrapper
// reserves all of them so adapted remote tools never collide.
const (
	learningCreateName = "learning_create"
	learningListName   = "learning_list"
	learningStatusName = "learning_status"
	learningDeleteName = "learning_delete"
	learningVerifyName = "learning_verify"
)

const maxLearningManageArgsBytes = 4 << 10

func (r *Runtime) learningManageAllowed(m platform.Message) bool {
	cfg := r.Learning
	return cfg.Enabled && r.allowed(m) &&
		((m.ChatID > 0 && cfg.Permissions.IncludePrivateChats) ||
			(m.ChatID < 0 && cfg.Permissions.IncludeGroupChats)) &&
		!cfg.Permissions.ExcludesTopic(m.ChatID, m.TopicID)
}

func isLearningManageTool(name string) bool {
	switch name {
	case learningCreateName, learningListName, learningStatusName, learningDeleteName, learningVerifyName:
		return true
	}
	return false
}

func learningManageSchemas() []llm.Tool {
	return []llm.Tool{
		{
			Name:        learningCreateName,
			Description: "Queue a standalone public learning topic for this chat's scheduled overnight research. Deduplicates existing topics and reports schedule and budget limits without starting immediate research.",
			Parameters: object(map[string]any{
				"topic": map[string]any{"type": "string", "minLength": 1, "maxLength": 512, "description": "Short standalone public research topic or question (no private data, paths, emails, or excluded terms)."},
			}, "topic"),
		},
		{
			Name:        learningListName,
			Description: "List learning topics and runs scoped to this chat, including states, stop reasons, linked notes, schedule, and daily budget usage.",
			Parameters: object(map[string]any{
				"state":  map[string]any{"type": "string", "enum": []string{"all", "queued", "active", "completed", "stopped"}, "description": "Optional state filter (default 'all')."},
				"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 20, "description": "Page size (default 10, max 20)."},
				"offset": map[string]any{"type": "integer", "minimum": 0, "description": "Pagination offset (default 0)."},
			}),
		},
		{
			Name:        learningStatusName,
			Description: "Inspect detailed progress, stop reason, transitions, queue status, and budget for one learning topic run_id, or omit run_id for this chat's overall learning status.",
			Parameters: object(map[string]any{
				"run_id": map[string]any{"type": "string", "maxLength": 128, "description": "Optional run_id from learning_create or learning_list."},
			}),
		},
		{
			Name:        learningDeleteName,
			Description: "Preview or delete a learning topic in this chat. Call with confirm:false (default) first to inspect and explain the exact scope for the topic, queued work, and existing saved notes; pass confirm:true to execute.",
			Parameters: object(map[string]any{
				"run_id":        map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "description": "Topic run_id from learning_create or learning_list."},
				"archive_notes": map[string]any{"type": "boolean", "description": "Also archive existing saved notes linked to this topic (default false keeps notes intact)."},
				"confirm":       map[string]any{"type": "boolean", "description": "False (default) returns a dry-run scope preview; set true after explaining the scope to execute deletion."},
			}, "run_id"),
		},
		{
			Name:        learningVerifyName,
			Description: "Re-verify cited sources for an existing saved learning note or topic run within learning source policies and budgets, preserving original sources, dates, and conflicting evidence. Locks further tools in this turn when evidence is returned.",
			Parameters: object(map[string]any{
				"note_id": map[string]any{"type": "string", "maxLength": 128, "description": "Saved note ID to re-verify (provide either note_id or run_id)."},
				"run_id":  map[string]any{"type": "string", "maxLength": 128, "description": "Topic run_id whose linked note should be re-verified (provide either note_id or run_id)."},
			}),
		},
	}
}

func (t *learningTools) executeManage(ctx context.Context, call llm.ToolCall) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !t.runtime.learningManageAllowed(t.owner) {
		return "", learning.ErrDenied
	}
	if len(call.Arguments) > maxLearningManageArgsBytes {
		return "", fmt.Errorf("arguments exceed size limit")
	}
	cfg := t.runtime.Learning
	allow := t.runtime.learningAllowFunc()
	partition := state.ChatResearchPartition(cfg, t.owner.Platform, t.owner.ChatID)
	coord := state.NewLearningCoordinator(t.runtime.Config.StateDir)

	var (
		result any
		err    error
		lock   bool
	)
	switch call.Name {
	case learningCreateName:
		var args struct {
			Topic string `json:"topic"`
		}
		if err := decodeArguments(call.Arguments, &args); err != nil {
			return "", err
		}
		result, err = coord.CreateLearningTopic(ctx, cfg, partition, args.Topic, allow)

	case learningListName:
		args := struct {
			State  string `json:"state"`
			Limit  int    `json:"limit"`
			Offset int    `json:"offset"`
		}{State: "all", Limit: 10}
		if len(bytes.TrimSpace(call.Arguments)) > 0 {
			if err := decodeArguments(call.Arguments, &args); err != nil {
				return "", err
			}
		}
		result, err = coord.ListLearningTopics(ctx, cfg, partition, args.State, args.Limit, args.Offset, allow)

	case learningStatusName:
		var args struct {
			RunID string `json:"run_id"`
		}
		if len(bytes.TrimSpace(call.Arguments)) > 0 {
			if err := decodeArguments(call.Arguments, &args); err != nil {
				return "", err
			}
		}
		result, err = coord.LearningTopicStatus(ctx, cfg, partition, strings.TrimSpace(args.RunID), allow)

	case learningDeleteName:
		var args struct {
			RunID        string `json:"run_id"`
			ArchiveNotes bool   `json:"archive_notes"`
			Confirm      bool   `json:"confirm"`
		}
		if err := decodeArguments(call.Arguments, &args); err != nil {
			return "", err
		}
		result, err = coord.DeleteLearningTopic(ctx, cfg, partition, strings.TrimSpace(args.RunID), args.ArchiveNotes, args.Confirm, allow)

	case learningVerifyName:
		var args struct {
			NoteID string `json:"note_id"`
			RunID  string `json:"run_id"`
		}
		if err := decodeArguments(call.Arguments, &args); err != nil {
			return "", err
		}
		fetch := t.runtime.learningFetch
		if fetch == nil {
			fetch = localtools.LearningFetch{Permissions: cfg.Permissions}
		}
		var verifyRes state.LearningVerifyResult
		verifyRes, err = coord.VerifyLearningEvidence(ctx, cfg, partition, args.NoteID, args.RunID, allow, fetch)
		if err == nil && verifyRes.HasEvidence {
			lock = true
		}
		result = verifyRes

	default:
		return "", learning.ErrDenied
	}
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return "", err
	}
	if lock {
		t.mu.Lock()
		t.recalled = true
		t.mu.Unlock()
	}
	return localtools.Limit(string(raw)), nil
}
