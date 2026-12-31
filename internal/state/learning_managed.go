package state

import (
	"context"
	"crypto/rand"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"q-agent/internal/learning"
	"q-agent/internal/platform"
)

// Keep the topic pointer and its overnight admission in the same atomic write.
// Only explicit chat requests get pointers. CLI and automatic runs stay private.
type managedTopic struct {
	Chat    string `json:"chat"`
	TopicID int64  `json:"topic_id"`
	ID      string `json:"id"`
}

const maxManaged = 128

var ErrTopicCapacity = errors.New("overnight slot or topic limit reached; no research scheduled")

type LearningTopic struct {
	ID         string            `json:"id"`
	Question   string            `json:"topic"`
	State      learning.RunState `json:"state"`
	StopReason string            `json:"stop_reason,omitempty"`
	Scheduled  bool              `json:"scheduled"`
	Spent      learning.Budget   `json:"spent"`
}

func (n learningNight) managedAllowed(id, partition string, cfg learning.Config, discovery *NightTopicDiscovery) bool {
	for _, m := range n.Managed {
		if m.ID != id {
			continue
		}
		if discovery == nil {
			return false
		}
		for _, chat := range discovery.ManagedChats {
			if chat.WorkspaceKey() != m.Chat || cfg.Permissions.ExcludesTopic(chat.ChatID, m.TopicID) {
				continue
			}
			key, err := learningPartitionKey(ChatResearchPartition(cfg, chat.Platform, chat.ChatID))
			return err == nil && key == partition
		}
		return false
	}
	return true
}

// ManageLearningTopics requires the learning directory lock. A verification
// gets a fresh ID so a pending confirmation cannot delete its replacement.
func (c *LearningCoordinator) ManageLearningTopics(ctx context.Context, cfg learning.Config, owner platform.Message, allow func(string) bool, action, arg string) ([]LearningTopic, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !cfg.Enabled || cfg.Permissions.ExcludesTopic(owner.ChatID, owner.TopicID) || allow == nil {
		return nil, learning.ErrDenied
	}
	part := ChatResearchPartition(cfg, owner.Platform, owner.ChatID)
	key, err := learningPartitionKey(part)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(filepath.Dir(c.dir), "night.json")
	n, err := loadLearningNight(path)
	if err != nil {
		return nil, err
	}
	chat := owner.WorkspaceKey()
	var topics []LearningTopic
	count, index := 0, -1
	query := strings.TrimSpace(arg)
	if action == "learning_create" && !validDiscoveredQuery(cfg, query, allow) {
		return nil, learning.ErrDenied
	}
	for i, m := range n.Managed {
		if m.Chat != chat || m.TopicID != owner.TopicID {
			continue
		}
		count++
		record, err := c.readAuthorizedResearch(ctx, cfg, m.ID, allow)
		if errors.Is(err, learning.ErrDenied) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if record.PartitionKey != key {
			continue
		}
		run := record.Run
		item := LearningTopic{ID: m.ID, Question: record.Question, State: run.State, StopReason: run.StopReason, Scheduled: n.Pending == m.ID || n.Active == m.ID, Spent: run.Spent}
		switch action {
		case "learning_list":
			topics = append(topics, item)
		case "learning_create":
			if automaticResearchID("run", key, query) == automaticResearchID("run", key, item.Question) {
				return []LearningTopic{item}, nil
			}
		default:
			if m.ID != arg {
				continue
			}
			switch action {
			case "learning_status":
				return []LearningTopic{item}, nil
			case "learning_delete":
				if !terminalLearningRun(run.State) {
					if err := c.Cancel(ctx, m.ID); err != nil {
						return nil, err
					}
				}
				if n.Pending == m.ID {
					n.Pending = ""
				}
				if n.Active == m.ID {
					n.clearActive()
				}
				n.Managed = slices.Delete(n.Managed, i, i+1)
				return nil, Atomic(path, n)
			case "learning_verify":
				if !terminalLearningRun(run.State) {
					return nil, ErrTopicCapacity
				}
				index, query = i, item.Question
			}
		}
	}
	if action == "learning_list" {
		return topics, nil
	}
	if (action != "learning_create" && index < 0) || !cfg.Schedule.Enabled || !validDiscoveredQuery(cfg, query, allow) {
		return nil, learning.ErrDenied
	}
	if n.Pending != "" || (index < 0 && (count >= 8 || len(n.Managed) >= maxManaged)) {
		return nil, ErrTopicCapacity
	}
	id := rand.Text()
	if err := c.create(ctx, part, id, rand.Text(), query, 2); err != nil {
		return nil, err
	}
	if index < 0 {
		n.Managed = append(n.Managed, managedTopic{chat, owner.TopicID, id})
	} else {
		n.Managed[index].ID = id
	}
	n.Pending = id
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := Atomic(path, n); err != nil {
		return nil, err
	}
	return []LearningTopic{{ID: id, Question: query, State: learning.RunQueued, Scheduled: true}}, nil
}
