package runtime

import (
	"context"
	"strings"
	"time"

	"q-agent/internal/platform"
	"q-agent/internal/redaction"
)

func (r *Runtime) allowed(m platform.Message) bool {
	if m.Platform != "telegram" {
		return false
	}
	// Private 1:1 chat: ChatID equals UserID and that ID is listed once.
	if m.ChatID > 0 {
		if m.ChatID != m.UserID {
			return false
		}
		for _, id := range r.Config.Telegram.AllowedUsers {
			if m.ChatID == id {
				return true
			}
		}
		return false
	}
	// Group/channel chat (negative ID): any sender is allowed when the
	// group itself is listed. No per-user enumeration required.
	if m.ChatID < 0 {
		for _, id := range r.Config.Telegram.AllowedGroups {
			if m.ChatID == id {
				return true
			}
		}
	}
	return false
}

// Handle commits the update before doing work. Authorized commands use the
// same path as prompts, and provisioning consumes the same concurrency slot.
// All progress logs here are console-only; user-visible replies go through reply().
//
// At-most-once: Accept persists before execution so a crash after Accept loses
// both the reply and its memory source (redelivery is dropped as duplicate).
// Moving Accept after CommitExchange would risk duplicate tool side effects,
// so memory inherits this window. In-process CommitExchange retries stay
// idempotent via LastSourceID.
func (r *Runtime) Handle(ctx context.Context, m platform.Message) error {
	accepted, err := r.Store.Accept(m.UpdateID)
	if err != nil {
		r.logf("[TELEGRAM] Update acceptance failed | update=%d error=%q", m.UpdateID, r.Options.Redaction.Text(redaction.Terminal, err.Error()))
		return err
	}
	if !accepted {
		r.logf("[TELEGRAM] Duplicate update skipped | update=%d", m.UpdateID)
		return nil
	}
	if !r.allowed(m) {
		r.logf("[TELEGRAM] Message rejected | update=%d chat=%d topic=%d user=%d reason=%q", m.UpdateID, m.ChatID, m.TopicID, m.UserID, "not approved")
		return nil
	}
	r.logf("[TELEGRAM] Message received | update=%d chat=%d topic=%d user=%d", m.UpdateID, m.ChatID, m.TopicID, m.UserID)
	if m.NonForumGroup {
		if collapsed, err := r.Store.CollapseNonForumSchedules(m.Platform, m.ChatID); err != nil {
			r.logf("[SCHEDULE] Non-forum schedule collapse failed | chat=%d error=%q", m.ChatID, r.Options.Redaction.Text(redaction.Terminal, err.Error()))
		} else if collapsed > 0 {
			r.logf("[SCHEDULE] Collapsed %d non-forum schedule(s) to topic 0 | chat=%d", collapsed, m.ChatID)
		}
	}
	if err := r.Store.RecordChat(m, time.Now()); err != nil {
		r.logf("[TELEGRAM] Chat recording failed | update=%d error=%q", m.UpdateID, r.Options.Redaction.Text(redaction.Terminal, err.Error()))
	}
	if m.CallbackID == "" && m.ReplyTo != nil && m.ReplyTo.FromSelf && strings.HasPrefix(m.ReplyTo.Text, questionPrefix) && m.Text != "/cancel" {
		return r.answerText(m)
	}
	if handled, err := r.inboundCommand(ctx, m); handled {
		return err
	}
	// Only authorized, accepted messages may cause a Telegram file download.
	// Photos are saved to the chat workspace inbox (and fed to vision) so the
	// agent can process them with tools across tasks; generic files below
	// share the same inbox, quota, and daily retention.
	if len(m.PhotoIDs) > 0 && !strings.HasPrefix(m.Text, "/") {
		if err := r.savePhotos(ctx, &m); err != nil {
			return r.reply(m, err.Error()+". Please resend it.")
		}
	} else {
		m.PhotoIDs = nil
	}
	// Generic files (documents, video, audio, voice, animation) are saved to
	// the chat workspace inbox before busy routing so follow-ups keep them.
	if len(m.Files) > 0 && !strings.HasPrefix(m.Text, "/") {
		if err := r.saveFiles(ctx, &m); err != nil {
			return r.reply(m, err.Error()+". Please resend it.")
		}
	} else {
		m.Files = nil
	}
	return r.admitInbound(ctx, m)
}

func (r *Runtime) inboundCommand(ctx context.Context, m platform.Message) (bool, error) {
	if m.CallbackID != "" {
		return true, r.handleCallback(ctx, m)
	}
	fields := strings.Fields(m.Text)
	if len(fields) > 0 {
		switch fields[0] {
		case "/update", "/restart":
			return true, r.maintenanceCommand(ctx, m, fields)
		case "/provider", "/model", "/think", "/max_steps", "/task_timeout", "/shell_timeout", "/settings":
			return true, r.chatSettings(m, fields)
		case "/companion":
			return true, r.companionCommand(m, fields)
		case "/rules":
			return true, r.instructionCommand(ctx, m, fields)
		case "/memory", "/remember", "/forget":
			return true, r.memoryCommand(m, fields)
		}
	}
	if m.Text == "/models" {
		return true, r.showModels(ctx, m)
	}
	return false, nil
}
