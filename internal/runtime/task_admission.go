package runtime

import (
	"context"
	"strings"

	"q-agent/internal/platform"
	"q-agent/internal/redaction"
)

func (r *Runtime) admitInbound(ctx context.Context, m platform.Message) error {
	r.mu.Lock()
	if r.active == nil {
		r.active = map[string]task{}
	}
	if r.shellPrompts == nil {
		r.shellPrompts = map[string]*shellDecision{}
	}
	if r.closed {
		r.mu.Unlock()
		return context.Canceled
	}
	key := m.WorkspaceKey()
	active, busy := r.active[key]
	// A pending shell-timeout prompt owns this conversation until resolved.
	// Allow status/help through; /cancel resolves as kill then cancels.
	if dec, ok := r.shellPrompts[key]; ok && dec.owner.UserID == m.UserID && dec.owner.TopicID == m.TopicID {
		if m.Text == "/cancel" {
			delete(r.shellPrompts, key)
			select {
			case dec.ch <- false:
			default:
			}
			// Fall through to normal cancellation below.
		} else if m.Text == "/status" || m.Text == "/help" || m.Text == "/memory" || m.Text == "/forget" || strings.HasPrefix(m.Text, "/memory ") || strings.HasPrefix(m.Text, "/remember") || strings.HasPrefix(m.Text, "/forget ") {
			// Let the switch handle these without consuming the prompt.
		} else if extend, isDecision := parseShellDecision(m.Text); isDecision {
			delete(r.shellPrompts, key)
			select {
			case dec.ch <- extend:
			default:
			}
			ack := "Shell termination requested."
			if extend {
				ack = "Shell continuing for another window."
			}
			r.mu.Unlock()
			r.logf("[SHELL] Timeout decision received | update=%d extend=%t", m.UpdateID, extend)
			return r.reply(m, ack)
		} else {
			r.mu.Unlock()
			return r.reply(m, "Shell is waiting: reply `extend` to continue or `kill` to stop it.")
		}
		active, busy = r.active[key]
	}
	if m.Text == "/help" {
		text := helpText()
		r.mu.Unlock()
		return r.reply(m, text)
	}
	switch m.Text {
	case "/status":
		text := r.statusLocked(m)
		r.mu.Unlock()
		return r.reply(m, text)
	case "/help":
		r.mu.Unlock()
		return r.reply(m, helpText())
	case "/memory":
		text := r.memoryShow(m)
		r.mu.Unlock()
		return r.reply(m, text)
	case "/forget":
		r.mu.Unlock()
		return r.forgetMemory(m)
	case "/cancel":
		p, pending := r.approvals[key]
		revoked := pending && p.user == m.UserID && p.topic == m.TopicID
		if revoked {
			r.dropApprovalLocked(key)
		}
		removed := r.cancelQueuedLocked(m)
		if busy && active.topic == m.TopicID {
			active.userCancelled = true
			r.active[key] = active
			active.cancel()
			r.logf("[RUN] Cancellation requested | update=%d queued_cancelled=%d", m.UpdateID, removed)
			r.mu.Unlock()
			return r.reply(m, "Cancellation requested.")
		}
		if removed > 0 {
			r.logf("[RUN] Queued cancellation | update=%d queued_cancelled=%d", m.UpdateID, removed)
			r.mu.Unlock()
			if removed == 1 {
				return r.reply(m, "Queued task cancelled.")
			}
			return r.reply(m, "Queued tasks cancelled.")
		}
		if revoked {
			r.mu.Unlock()
			return r.reply(m, "Pending approval cancelled.")
		}
		r.logf("[RUN] Cancellation skipped; no active task | update=%d", m.UpdateID)
		r.mu.Unlock()
		return r.reply(m, "No active task in this conversation.")
	case "/new":
		if busy && active.topic == m.TopicID {
			r.logf("[RUN] Conversation reset rejected; task active | update=%d", m.UpdateID)
			r.mu.Unlock()
			return r.reply(m, "This conversation is busy. Use /cancel before /new.")
		}
		err := r.Store.Reset(m.ConversationKey())
		r.mu.Unlock()
		if err != nil {
			r.logf("[RUN] Conversation reset failed | update=%d error=%q", m.UpdateID, r.Options.Redaction.Text(redaction.Terminal, err.Error()))
			return err
		}
		r.logf("[RUN] Conversation cleared | update=%d", m.UpdateID)
		return r.reply(m, "Conversation cleared. Workspace and pending memory sources retained.")
	}
	// Keep command and shell-decision parsing on the user's actual text. Fold
	// reply context once here so new tasks, steers, and late follow-ups all
	// retain it through the ordinary prompt/history path.
	m = withReplyContext(m)
	limit := r.Config.Limits.MaxConcurrent
	if r.Maintenance != nil && r.Maintenance.Busy() {
		r.mu.Unlock()
		return r.reply(m, "Service maintenance is in progress. Try again after startup completes.")
	}
	if limit <= 0 {
		limit = 2
	}
	if busy && active.topic == m.TopicID && active.user == m.UserID {
		err := r.steerLocked(m, active)
		r.mu.Unlock()
		return err
	}
	if busy || r.runningLocked() >= limit {
		err := r.queueTaskLocked(m)
		r.mu.Unlock()
		return err
	}
	err := r.startLocked(ctx, m, "")
	r.mu.Unlock()
	return err
}
