package state

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestWorkTaskCheckpoints(t *testing.T) {
	s, m, _ := scheduleFixture(t)
	m.Text = "do not persist this message"
	steps := []PlanStep{{Text: "collect"}, {Text: "report", DependsOn: []int{1}}}
	v, err := s.CreateTask(m, "budget", steps)
	check(t, err)
	dup, err := s.CreateTask(m, "budget", steps)
	check(t, err)
	if dup.ID != v.ID {
		t.Fatal("duplicate creation")
	}
	if _, err := s.ChangeTask(m, v.ID, 1, "update", TaskChange{Step: 2}); err == nil {
		t.Fatal("skipped dependency")
	}
	c := TaskChange{Step: 1, Progress: "collected", Artifact: "data/items.csv"}
	for range 2 {
		got, err := s.ChangeTask(m, v.ID, 1, "update", c)
		check(t, err)
		if got.Revision != 2 || !got.Steps[0].Done {
			t.Fatal(got)
		}
	}
	if _, err := s.ChangeTask(m, v.ID, 1, "cancel", TaskChange{}); err == nil {
		t.Fatal("stale cancellation")
	}
	_, err = s.ChangeTask(m, v.ID, 2, "append", TaskChange{Append: []PlanStep{{Text: "verify", DependsOn: []int{2}}}})
	check(t, err)
	_, err = s.ChangeTask(m, v.ID, 3, "pause", TaskChange{Reason: "awaiting input"})
	check(t, err)
	data, err := os.ReadFile(s.taskPath(m))
	check(t, err)
	if strings.Contains(string(data), m.Text) {
		t.Fatal("saved source message")
	}
	s, err = Open(s.dir, nil)
	check(t, err)
	list, err := s.ListTasks(m)
	check(t, err)
	if len(list) != 1 || list[0].Status != "paused" || list[0].Reason != "awaiting input" || list[0].Steps[0].Artifact != c.Artifact {
		t.Fatal(list)
	}
	for i := range 3 {
		other := m
		switch i {
		case 0:
			other.ChatID++
		case 1:
			other.UserID++
		case 2:
			other.TopicID++
		}
		if _, err := s.ChangeTask(other, v.ID, 4, "resume", TaskChange{}); err == nil {
			t.Fatal("owner scope")
		}
		if tasks, err := s.ListTasks(other); err != nil || len(tasks) != 0 {
			t.Fatal("leaked list")
		}
	}
	_, err = s.ChangeTask(m, v.ID, 4, "resume", TaskChange{})
	check(t, err)
	_, err = s.ChangeTask(m, v.ID, 5, "update", TaskChange{Step: 2})
	check(t, err)
	done, err := s.ChangeTask(m, v.ID, 6, "update", TaskChange{Step: 3})
	check(t, err)
	if done.Status != "completed" {
		t.Fatal(done)
	}
	if _, err := s.ChangeTask(m, v.ID, 7, "resume", TaskChange{}); err == nil {
		t.Fatal("reopened completed task")
	}
}

func TestWorkTaskLimitsAndCancellation(t *testing.T) {
	s, m, _ := scheduleFixture(t)
	for _, steps := range [][]PlanStep{nil, {{Text: "cyclic", DependsOn: []int{1}}}, {{Text: "api_key=bad"}}, make([]PlanStep, 13), {{Text: "fake", Done: true}}} {
		if _, err := s.CreateTask(m, "bad", steps); err == nil {
			t.Fatal("accepted invalid steps")
		}
	}
	steps := []PlanStep{{Text: "step"}}
	var v TaskDetail
	for i := range maxTasks {
		var err error
		v, err = s.CreateTask(m, fmt.Sprint(i), steps)
		check(t, err)
	}
	if _, err := s.CreateTask(m, "overflow", steps); err == nil {
		t.Fatal("too many open tasks")
	}
	for _, change := range []TaskChange{{Progress: "api_key=12345"}, {Step: 1, Artifact: "../other"}, {Progress: strings.Repeat("a", 257)}} {
		if _, err := s.ChangeTask(m, v.ID, 1, "update", change); err == nil {
			t.Fatal("bad update")
		}
	}
	for range 2 {
		_, err := s.ChangeTask(m, v.ID, 1, "cancel", TaskChange{Reason: "withdrawn"})
		check(t, err)
	}
	if _, err := s.ChangeTask(m, v.ID, 2, "resume", TaskChange{}); err == nil {
		t.Fatal("resumed cancelled")
	}
	_, err := s.CreateTask(m, "replacement", steps)
	check(t, err)
	list, err := s.ListTasks(m)
	check(t, err)
	if len(list) != maxTasks {
		t.Fatal("retention")
	}
}

func TestWorkTaskUploadRecovery(t *testing.T) {
	for _, status := range []string{"delivered", "unknown", "rejected"} {
		t.Run(status, func(t *testing.T) {
			s, m, _ := scheduleFixture(t)
			v, err := s.CreateTask(m, "report", []PlanStep{{Text: "send"}})
			check(t, err)
			queue := func() error {
				return s.QueueTaskUpload(t.Context(), m, v.ID, "document", "report.txt", "", []byte("report"))
			}
			check(t, queue())
			item, _ := s.Pending()
			check(t, s.BeginUpload(item.ID))
			s, err = Open(s.dir, nil)
			check(t, err)
			resume := func() (TaskDetail, error) { return s.ChangeTask(m, v.ID, 1, "resume", TaskChange{}) }
			if _, err = resume(); !errors.Is(err, ErrTaskQueued) {
				t.Fatal(err)
			}
			switch status {
			case "unknown":
				check(t, s.FinishUpload(item.ID, "check delivery"))
			case "rejected":
				check(t, s.RejectUpload(item.ID, "rejected"))
			case "delivered":
				check(t, s.FinishUpload(item.ID, ""))
			}
			s, err = Open(s.dir, nil)
			check(t, err)
			result, err := resume()
			if status == "unknown" {
				if !errors.Is(err, ErrTaskReview) {
					t.Fatal(err)
				}
			} else {
				check(t, err)
			}
			if len(result.Operations) != 1 || !strings.Contains(result.Operations[0], status) {
				t.Fatal(result)
			}
			if queue() == nil {
				t.Fatal("replayed file")
			}
		})
	}
}

func TestWorkTaskIntentBeforeDispatch(t *testing.T) {
	s, m, _ := scheduleFixture(t)
	v, err := s.CreateTask(m, "report", []PlanStep{{Text: "post"}})
	check(t, err)
	begin := func() error { return s.BeginTaskEffect(m, v.ID, "remote__post", "key") }
	save := s.atomic
	s.atomic = func(string, any) error { return errors.New("disk failure") }
	if begin() == nil {
		t.Fatal("dispatch without persisted intent")
	}
	s.atomic = save
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- begin() }()
	}
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatal("expected one dispatch", first, second)
	}
	s.atomic = func(string, any) error { return errors.New("disk failure") }
	if s.FinishTaskEffect(m, v.ID, "key") == nil {
		t.Fatal("lost receipt")
	}
	s, err = Open(s.dir, nil)
	check(t, err)
	if _, err = s.ChangeTask(m, v.ID, 1, "resume", TaskChange{}); !errors.Is(err, ErrTaskReview) {
		t.Fatal(err)
	}
}
