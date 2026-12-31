package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"path/filepath"

	"q-agent/internal/learning"
	"q-agent/internal/llm"
	"q-agent/internal/localtools"
	"q-agent/internal/state"
)

var learningManagementNames = []string{"learning_create", "learning_list", "learning_status", "learning_delete", "learning_verify"}

func (t *memoryTools) learningManagementAllowed(name string) bool {
	cfg := t.runtime.Learning
	if !t.enabled() || !cfg.Enabled || !t.runtime.learningDiscoveryAllowed(t.owner) || cfg.Permissions.ExcludesTopic(t.owner.ChatID, t.owner.TopicID) {
		return false
	}
	switch name {
	case "learning_create", "learning_verify":
		return cfg.Schedule.Enabled && !cfg.Permissions.BlocksDomain(localtools.LearningSearchDomain)
	case "learning_delete":
		_, ok := t.runtime.Sink.(approvalSink)
		return ok
	}
	return true
}

func (t *memoryTools) learningManagementSchemas() []llm.Tool {
	var tools []llm.Tool
	for _, name := range learningManagementNames {
		if !t.learningManagementAllowed(name) {
			continue
		}
		params := object(map[string]any{"id": map[string]any{"type": "string", "description": "Current run ID from learning_list."}}, "id")
		var desc string
		switch name {
		case "learning_create":
			desc = "Only on explicit request, queue a public research question for overnight learning. Report schedule and budget. No immediate search."
			params = object(map[string]any{"topic": map[string]any{"type": "string", "description": "Public search text, max 512 bytes. No personal data, URLs or secrets."}}, "topic")
		case "learning_list":
			desc = "List explicitly requested learning topics in this chat and thread."
			params = object(map[string]any{})
		case "learning_status":
			desc = "Inspect learning progress, stop reason and usage."
		case "learning_delete":
			desc = "Request Telegram approval to remove a learning topic and cancel unfinished work. Notes and history remain."
		case "learning_verify":
			desc = "On explicit request, queue another overnight evidence check for a finished topic. Keeps old evidence. Report new ID, schedule and budget."
		}
		tools = append(tools, llm.Tool{Name: name, Description: desc, Parameters: params})
	}
	return tools
}

func (t *memoryTools) learningOperation(ctx context.Context, name, arg string) ([]state.LearningTopic, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !t.learningManagementAllowed(name) {
		return nil, learning.ErrDenied
	}
	unlock, err := state.Lock(filepath.Join(t.runtime.Config.StateDir, "learning"))
	if err != nil {
		return nil, errors.New("learning storage busy or unavailable")
	}
	defer unlock()
	topics, err := state.NewLearningCoordinator(t.runtime.Config.StateDir).ManageLearningTopics(ctx, t.runtime.Learning, t.owner, t.runtime.learningAllowFunc(), name, arg)
	if err != nil && !errors.Is(err, state.ErrTopicCapacity) && ctx.Err() == nil {
		return nil, learning.ErrDenied
	}
	return topics, err
}

func (t *memoryTools) manageLearning(ctx context.Context, call llm.ToolCall) (string, error) {
	if !t.learningManagementAllowed(call.Name) || len(call.Arguments) > 4096 {
		return "", learning.ErrDenied
	}
	name := call.Name
	var arg string
	switch name {
	case "learning_create":
		var a struct {
			Topic string `json:"topic"`
		}
		if decodeArguments(call.Arguments, &a) != nil || a.Topic == "" {
			return "", learning.ErrDenied
		}
		arg = a.Topic
	case "learning_list":
		if decodeArguments(call.Arguments, &struct{}{}) != nil {
			return "", learning.ErrDenied
		}
	default:
		var a struct {
			ID string `json:"id"`
		}
		if decodeArguments(call.Arguments, &a) != nil || a.ID == "" {
			return "", learning.ErrDenied
		}
		arg = a.ID
	}
	if name == "learning_delete" {
		topics, err := t.learningOperation(ctx, "learning_status", arg)
		if err != nil {
			return "", err
		}
		item := topics[0]
		// Retain only the route and runtime while waiting for confirmation.
		target := &memoryTools{scheduleTools: &scheduleTools{runtime: t.runtime, owner: t.owner}, interactive: true}
		preview := fmt.Sprintf("刪除自學主題「%s」？\n工作 %s（%s）\n將移除主題並取消這輪尚未完成的工作。既有筆記、來源、證據與研究紀錄會保留。", html.EscapeString(item.Question), item.ID, item.State)
		err = t.runtime.sendApproval(ctx, t.owner, approvalAction{preview: preview, confirm: "刪除主題", apply: func(ctx context.Context) (string, error) {
			_, err := target.learningOperation(ctx, "learning_delete", item.ID)
			if err != nil {
				return "", err
			}
			return "已移除自學主題，既有筆記與研究紀錄已保留。", nil
		}})
		if err != nil {
			return "", err
		}
		return "Awaiting Telegram confirmation. Nothing deleted yet.", nil
	}
	topics, err := t.learningOperation(ctx, name, arg)
	if err != nil {
		return "", err
	}
	var result any
	switch name {
	case "learning_list":
		rows := make([]map[string]any, 0, len(topics))
		for _, item := range topics {
			rows = append(rows, map[string]any{"id": item.ID, "topic": truncateUTF8(item.Question, 112), "state": item.State, "scheduled": item.Scheduled})
		}
		result = rows
	case "learning_status":
		result = topics[0]
	default:
		cfg := t.runtime.Learning
		result = map[string]any{"current": topics[0], "immediate_search": false, "schedule": cfg.Schedule, "per_question_limit": cfg.PerQuestion, "per_run_limit": cfg.PerRun, "shared_daily_limit": cfg.GlobalDaily, "global_notes": cfg.Isolation == learning.IsolationGlobal}
	}
	data, err := json.Marshal(result)
	if err != nil || len(data) > learningRecallMaxBytes {
		return "", errors.New("learning result too large")
	}
	return string(data), nil
}
