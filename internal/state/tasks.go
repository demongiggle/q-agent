package state

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"q-agent/internal/platform"
)

const maxTasks = 32
const maxTaskEffects = 32

var ErrTaskReview = errors.New("check uncertain operations before resuming")
var ErrTaskQueued = errors.New("attachment still queued; check again after delivery")

type PlanStep struct {
	Text      string `json:"text"`
	DependsOn []int  `json:"depends_on,omitempty"`
	Done      bool   `json:"done,omitempty"`
	Artifact  string `json:"artifact,omitempty"`
}

type WorkTask struct {
	ID       string     `json:"id"`
	Title    string     `json:"title"`
	Revision int        `json:"revision"`
	Status   string     `json:"status"`
	Steps    []PlanStep `json:"steps"`
	Progress string     `json:"progress,omitempty"`
	Reason   string     `json:"reason,omitempty"`
}

type TaskChange struct {
	Append   []PlanStep `json:"-"`
	Step     int        `json:"step,omitempty"`
	Artifact string     `json:"artifact,omitempty"`
	Progress string     `json:"progress,omitempty"`
	Reason   string     `json:"reason,omitempty"`
}

type taskEffect struct {
	Key    string
	Tool   string
	Status string
}

type taskRecord struct {
	WorkTask
	Owner      platform.Message
	Creation   string
	LastChange string
	Effects    []taskEffect
}

type TaskDetail struct {
	WorkTask
	Operations []string `json:"operations,omitempty"`
}

func (r taskRecord) detail() TaskDetail {
	d := TaskDetail{WorkTask: r.WorkTask}
	for _, e := range r.Effects {
		d.Operations = append(d.Operations, e.Tool+" "+e.Status)
	}
	return d
}

func taskHash(v any) string {
	data, _ := json.Marshal(v)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (s *Store) taskPath(m platform.Message) string {
	return filepath.Join(s.dir, "tasks", fmt.Sprintf("%s-%d-%d.json", m.WorkspaceKey(), m.TopicID, m.UserID))
}

// Read fresh records under Store.mu. A failed atomic write never mutates
// a live checkpoint. Each file belongs to one chat, topic and creator.
func (s *Store) tasksLocked(m platform.Message) ([]taskRecord, error) {
	if m.Platform != "telegram" || m.ChatID == 0 || m.UserID <= 0 {
		return nil, errors.New("invalid task owner")
	}
	var records []taskRecord
	if err := read(s.taskPath(m), &records); err != nil || len(records) > maxTasks {
		return nil, errors.New("cannot read task checkpoints")
	}
	for _, r := range records {
		if !sameOwner(m, r.Owner) || r.ID == "" || r.Revision < 1 || len(r.Steps) == 0 || len(r.Steps) > 12 || len(r.Effects) > maxTaskEffects {
			return nil, errors.New("invalid task checkpoint")
		}
	}
	return records, nil
}
func (s *Store) saveTasks(m platform.Message, records []taskRecord) error {
	if err := s.atomic(s.taskPath(m), records); err != nil {
		return errors.New("cannot persist task checkpoint")
	}
	return nil
}
func (s *Store) taskText(text string, limit int) bool {
	encoded, _ := json.Marshal(text)
	return len(encoded) <= limit+2 && utf8.ValidString(text) && strings.TrimSpace(text) != "" && !s.policy.ContainsSecret(text) && strings.IndexFunc(text, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) < 0
}

func (s *Store) CreateTask(m platform.Message, title string, steps []PlanStep) (TaskDetail, error) {
	if !s.taskText(title, 128) || len(steps) < 1 || len(steps) > 12 {
		return TaskDetail{}, errors.New("expected a short safe title and 1-12 steps")
	}
	if err := s.validateSteps(steps, 0); err != nil {
		return TaskDetail{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	records, err := s.tasksLocked(m)
	if err != nil {
		return TaskDetail{}, err
	}
	key := taskHash([]any{title, steps})
	remove := -1
	for i, r := range records {
		terminal := r.Status == "completed" || r.Status == "cancelled"
		if r.Creation == key && (!terminal || r.Owner.UpdateID == m.UpdateID) {
			return r.detail(), nil
		}
		if terminal && remove < 0 && !s.pendingTaskUpload(r.ID) {
			remove = i
		}
	}
	if len(records) >= maxTasks {
		if remove < 0 {
			return TaskDetail{}, errors.New("task limit reached (32)")
		}
		records = append(records[:remove], records[remove+1:]...)
	}
	r := taskRecord{WorkTask: WorkTask{ID: rand.Text(), Title: title, Revision: 1, Status: "active", Steps: steps}, Owner: platform.Message{Platform: m.Platform, ChatID: m.ChatID, TopicID: m.TopicID, UserID: m.UserID, UpdateID: m.UpdateID}, Creation: key}
	if err := s.saveTasks(m, append(records, r)); err != nil {
		return TaskDetail{}, err
	}
	return r.detail(), nil
}

func (s *Store) ListTasks(m platform.Message) ([]WorkTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	records, err := s.tasksLocked(m)
	if err != nil {
		return nil, err
	}
	out := make([]WorkTask, 0, len(records))
	for i := len(records) - 1; i >= 0; i-- {
		out = append(out, records[i].WorkTask)
	}
	return out, nil
}
func (s *Store) findTaskLocked(m platform.Message, id string) ([]taskRecord, *taskRecord, error) {
	records, err := s.tasksLocked(m)
	if err != nil {
		return nil, nil, err
	}
	for i := range records {
		if records[i].ID == id {
			return records, &records[i], nil
		}
	}
	return nil, nil, errors.New("task unavailable")
}
func (s *Store) Task(m platform.Message, id string) (TaskDetail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, r, err := s.findTaskLocked(m, id)
	if err != nil {
		return TaskDetail{}, err
	}
	return r.detail(), nil
}
func (r taskRecord) uncertain() bool {
	for _, e := range r.Effects {
		if e.Status == "unknown" {
			return true
		}
	}
	return false
}
func (s *Store) pendingTaskUpload(id string) bool {
	for _, reply := range s.outbox {
		if reply.Upload != nil && reply.Upload.TaskID == id {
			return true
		}
	}
	return false
}

func (s *Store) ChangeTask(m platform.Message, id string, rev int, action string, c TaskChange) (TaskDetail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	records, r, err := s.findTaskLocked(m, id)
	if err != nil {
		return TaskDetail{}, err
	}
	fingerprint := taskHash([]any{rev, action, c, c.Append})
	if r.LastChange == fingerprint && rev+1 == r.Revision && (!r.uncertain() || action == "pause" || action == "cancel") {
		return r.detail(), nil
	}
	if rev != r.Revision {
		return TaskDetail{}, errors.New("stale task revision; list the task again")
	}
	if r.Status == "completed" || r.Status == "cancelled" {
		return TaskDetail{}, errors.New("task already closed")
	}
	if c.Reason != "" && !s.taskText(c.Reason, 192) || c.Progress != "" && !s.taskText(c.Progress, 256) {
		return TaskDetail{}, errors.New("invalid or sensitive task note")
	}
	if action != "cancel" && action != "pause" && r.uncertain() {
		if s.pendingTaskUpload(id) {
			return r.detail(), ErrTaskQueued
		}
		if action != "review" {
			return r.detail(), ErrTaskReview
		}
	}
	switch action {
	case "append":
		if r.Status != "active" {
			return TaskDetail{}, errors.New("resume before extending the plan")
		}
		if err := s.validateSteps(c.Append, len(r.Steps)); err != nil {
			return TaskDetail{}, err
		}
		r.Steps = append(r.Steps, c.Append...)
	case "review":
		if !r.uncertain() {
			return TaskDetail{}, errors.New("nothing to review")
		}
		for i := range r.Effects {
			if r.Effects[i].Status == "unknown" {
				r.Effects[i].Status = "checked-skip"
			}
		}
	case "resume":
		if r.Status == "active" {
			return r.detail(), nil
		}
		r.Status = "active"
		r.Reason = ""
	case "cancel", "pause":
		if action == "cancel" {
			r.Status = "cancelled"
		} else {
			r.Status = "paused"
		}
		r.Reason = c.Reason
		if r.Reason == "" {
			r.Reason = r.Status
		}
	case "update":
		if r.Status != "active" || c.Step < 0 || c.Step > len(r.Steps) || c.Step == 0 && (c.Progress == "" || c.Artifact != "") {
			return TaskDetail{}, errors.New("resume first and provide progress or a valid step")
		}
		if c.Step != 0 {
			step := &r.Steps[c.Step-1]
			if step.Done {
				return TaskDetail{}, errors.New("step already completed")
			}
			for _, dep := range step.DependsOn {
				if dep < 1 || dep >= c.Step || !r.Steps[dep-1].Done {
					return TaskDetail{}, errors.New("finish dependencies first")
				}
			}
			if c.Artifact != "" && (!s.taskText(c.Artifact, 128) || !fs.ValidPath(c.Artifact) || strings.Contains(c.Artifact, "\\") || c.Artifact == ".") {
				return TaskDetail{}, errors.New("invalid artifact path")
			}
			step.Done = true
			step.Artifact = c.Artifact
			r.Status = "completed"
			for _, item := range r.Steps {
				if !item.Done {
					r.Status = "active"
					break
				}
			}
		}
		if c.Progress != "" {
			r.Progress = c.Progress
		}
	default:
		return TaskDetail{}, errors.New("invalid task operation")
	}
	r.Revision++
	r.LastChange = fingerprint
	if err := s.saveTasks(m, records); err != nil {
		return TaskDetail{}, err
	}
	return r.detail(), nil
}

// Commit an intent before dispatch. Never persist arguments or output.
// A crash between dispatch and receipt leaves the intent unresolved.
func (s *Store) BeginTaskEffect(m platform.Message, id, tool, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginEffectLocked(m, id, tool, key)
}
func (s *Store) beginEffectLocked(m platform.Message, id, tool, key string) error {
	records, r, err := s.findTaskLocked(m, id)
	if err != nil {
		return err
	}
	if r.Status != "active" {
		return errors.New("task is not active")
	}
	for _, e := range r.Effects {
		if e.Key == key {
			return errors.New("operation already recorded; do not replay")
		}
		if e.Status == "unknown" {
			queued := false
			for _, reply := range s.outbox {
				if u := reply.Upload; u != nil && u.TaskID == id && uploadKey(u.Digest) == e.Key {
					queued = true
					break
				}
			}
			if !queued {
				return ErrTaskReview
			}
		}
	}
	if len(r.Effects) >= maxTaskEffects || !s.taskText(tool, 64) || len(key) > 72 || key == "" {
		return errors.New("task operation limit or invalid name")
	}
	r.Effects = append(r.Effects, taskEffect{Key: key, Tool: tool, Status: "unknown"})
	return s.saveTasks(m, records)
}

func (s *Store) FinishTaskEffect(m platform.Message, id, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finishEffectLocked(m, id, key, "executed")
}
func (s *Store) finishEffectLocked(m platform.Message, id, key, status string) error {
	records, r, err := s.findTaskLocked(m, id)
	if err != nil {
		return err
	}
	for i, e := range r.Effects {
		if e.Key == key {
			if e.Status != "unknown" {
				return nil
			}
			r.Effects[i].Status = status
			return s.saveTasks(m, records)
		}
	}
	return errors.New("task operation missing")
}
func uploadKey(digest [32]byte) string { return fmt.Sprintf("file:%x", digest) }

func (s *Store) validateSteps(steps []PlanStep, offset int) error {
	if len(steps) == 0 || len(steps)+offset > 12 {
		return errors.New("expected 1-12 total steps")
	}
	for n, step := range steps {
		i := n + offset
		if !s.taskText(step.Text, 128) || step.Done || step.Artifact != "" || len(step.DependsOn) > i {
			return errors.New("invalid new step")
		}
		seen := map[int]bool{}
		for _, dep := range step.DependsOn {
			if dep < 1 || dep > i || seen[dep] {
				return errors.New("dependencies must be distinct earlier step numbers starting at 1")
			}
			seen[dep] = true
		}
	}
	return nil
}
