package runtime

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"q-agent/internal/platform"
)

const questionPrefix = "❓ q-agent · "
const maxQuestions = 8

type questionSink interface {
	SendQuestion(context.Context, platform.Message, string, *platform.InlineKeyboard) (int64, error)
	AnswerCallback(context.Context, string, string) error
	React(context.Context, platform.Message, string) error
}

type question struct {
	token                   string
	message, user, topic    int64
	choices                 []string
	answer                  chan string
	resume                  chan struct{}
	parked, ready, answered bool
	expires                 time.Time
}

// The workspace stays occupied. Only the model execution slot is lent to
// other chats. Bound the number of sleeping tasks independently.
func (r *Runtime) runningLocked() int {
	n := len(r.active)
	for _, q := range r.questions {
		if q.parked {
			n--
		}
	}
	return n
}

func (r *Runtime) resumeQuestionsLocked() {
	limit := r.Config.Limits.MaxConcurrent
	if limit <= 0 {
		limit = 2
	}
	for _, q := range r.questions {
		if q.parked && q.ready && r.runningLocked() < limit {
			q.parked = false
			close(q.resume)
		}
	}
}

func (r *Runtime) ask(ctx context.Context, sink questionSink, m platform.Message, prompt string, choices []string, ttl time.Duration) (string, error) {
	q := &question{token: rand.Text(), user: m.UserID, topic: m.TopicID, choices: choices, answer: make(chan string, 1), resume: make(chan struct{})}
	var kb *platform.InlineKeyboard
	if len(choices) > 0 {
		kb = &platform.InlineKeyboard{}
		for i, label := range choices {
			data := fmt.Sprintf("question:%s:pick:%d", q.token, i)
			kb.Rows = append(kb.Rows, []platform.InlineButton{{Text: label, Data: data}})
		}
	}
	answer, err := r.waitForInput(ctx, m, q, ttl, func() (int64, error) {
		sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		id, err := sink.SendQuestion(sendCtx, m, questionPrefix+prompt, kb)
		cancel()
		if err != nil || id <= 0 {
			return 0, errors.New("question delivery uncertain; do not resend")
		}

		return id, nil
	})
	if err != nil {
		return "", err
	}
	if answer == "" {
		return `{"status":"expired"}`, nil
	}
	return taskJSON(map[string]string{"status": "answered", "answer": answer})
}

// Share execution slots while waiting for a reply or a one-shot approval.
func (r *Runtime) waitForInput(ctx context.Context, m platform.Message, q *question, ttl time.Duration, send func() (int64, error)) (string, error) {
	key := m.WorkspaceKey()
	r.mu.Lock()
	active, ok := r.active[key]
	if !ok || r.closed || active.updateID != m.UpdateID || active.topic != m.TopicID || active.user != m.UserID || active.ctx.Err() != nil || len(r.questions) >= maxQuestions || r.questions[key] != nil {
		r.mu.Unlock()
		return "", errors.New("question unavailable")
	}
	if r.questions == nil {
		r.questions = map[string]*question{}
	}
	r.questions[key] = q
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.questions, key)
		r.mu.Unlock()
	}()
	if active.interactive != nil {
		active.interactive()
	}
	id, err := send()
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	q.message = id
	q.expires = time.Now().Add(ttl)
	q.parked = true
	r.drainQueuedLocked(active.parent)
	r.mu.Unlock()
	timer := time.NewTimer(ttl)
	defer timer.Stop()
	var answer string
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case answer = <-q.answer:
	case <-timer.C:
	}
	r.mu.Lock()
	// A reply claimed before the deadline wins a race with the timer.
	if answer == "" && q.answered {
		answer = <-q.answer
	}
	q.ready = true
	r.resumeQuestionsLocked()
	r.mu.Unlock()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-q.resume:
	}
	return answer, nil
}

func (r *Runtime) claimAnswer(m platform.Message, id int64, token string, index int, text string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := m.WorkspaceKey()
	q := r.questions[key]
	if q == nil || r.closed || q.answered || q.ready || !r.allowed(m) || q.message != id || id <= 0 || q.user != m.UserID || q.topic != m.TopicID || !time.Now().Before(q.expires) || r.active[key].ctx.Err() != nil {
		return false
	}
	if len(q.choices) > 0 {
		if token != q.token || index < 0 || index >= len(q.choices) {
			return false
		}
		text = q.choices[index]
	} else if token != "" || strings.TrimSpace(text) == "" || len(text) > 2048 || len(m.Files) > 0 || len(m.PhotoIDs) > 0 {
		return false
	}
	q.answered = true
	q.answer <- text
	return true
}

func (r *Runtime) answerText(m platform.Message) error {
	if r.Options.Redaction.ContainsSecret(m.Text) {
		return r.reply(m, "請勿提供密碼或金鑰，請重新回覆問題。")
	}
	if !r.claimAnswer(m, m.ReplyTo.MessageID, "", -1, m.Text) {
		return r.reply(m, "未採用此回覆。請由原提問者在有效期限內直接回覆文字或按下選項。")
	}
	return nil
}

func (r *Runtime) answerButton(ctx context.Context, m platform.Message, parts []string) error {
	sink, ok := r.Sink.(questionSink)
	if !ok || ctx.Err() != nil || m.CallbackID == "" {
		return nil
	}
	idx, err := strconv.Atoi(parts[3])
	notice := "選項已過期或不屬於你。"
	if err == nil && parts[2] == "pick" && parts[1] != "" && r.claimAnswer(m, m.MessageID, parts[1], idx, "") {
		notice = "已收到選擇。"
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_ = sink.AnswerCallback(ctx, m.CallbackID, notice)
	return nil
}
