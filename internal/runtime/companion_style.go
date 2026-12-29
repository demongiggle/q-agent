package runtime

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"q-agent/internal/redaction"
	"q-agent/internal/state"
)

// Extract bounded values only. Even a pinned preference can contain an
// old event, a project name or a request to follow up on a past task.
const (
	zhStylePrefix = `(?:使用者|用戶)?(?:偏好|喜歡|請|希望)(?:使用|用)?`
	enStylePrefix = `(?:user )?prefers? `
)

var companionStylePatterns = []struct {
	field string
	match *regexp.Regexp
}{
	{"address", regexp.MustCompile(`(?i)^(?:(?:使用者|用戶)?(?:希望|偏好)?(?:被)?(?:請)?` +
		`(?:稱呼我為?|叫我|稱呼使用者為|稱呼用戶為|稱為|稱呼為|稱呼[:：])|(?:please call me|call me|(?:user )?prefers to be called) )` +
		`\s*["「『]?([\p{Han}]{1,6}|[a-z][a-z0-9_-]{0,23})["」』]?$`)},
	{"language", regexp.MustCompile(`(?i)^(?:` + zhStylePrefix + `|` + enStylePrefix + `|reply in |用|使用)?` +
		`(繁體中文|繁體|简体中文|簡體中文|英文|日文|中文|traditional chinese|simplified chinese|english|japanese)` +
		`(?:回覆|回答|溝通| replies| responses)?$`)},
	{"tone", regexp.MustCompile(`(?i)^(?:` + zhStylePrefix + `|` + enStylePrefix + `)` +
		`(簡短|簡潔|精簡|溫柔|輕鬆|幽默|正式|concise|brief|friendly|gentle|formal)(?:的)?(?:語氣|回覆|回答| replies| responses| tone)?$`)},
}

func (r *Runtime) companionStyle(chat state.ChatRecordWithKey, now time.Time) string {
	if !r.Config.Memory.Enabled {
		return ""
	}
	mem, err := r.Store.LoadMemory(chat.Key)
	if err != nil {
		return ""
	}
	var styles []string
	for _, pattern := range companionStylePatterns {
		// A chat-wide group note cannot identify the current speaker.
		if pattern.field == "address" && chat.Record.ChatID < 0 {
			continue
		}
		for i := len(mem.Entries) - 1; i >= 0; i-- {
			entry := mem.Entries[i]
			if entry.Kind != "preference" || entry.Expired(now) {
				continue
			}
			text := strings.Trim(strings.TrimSpace(entry.Text), "。.!！")
			if match := pattern.match.FindStringSubmatch(text); match != nil && r.Options.Redaction.Text(redaction.Remote, text) == text {
				styles = append(styles, fmt.Sprintf("%s=%q", pattern.field, match[1]))
				break
			}
		}
	}
	return strings.Join(styles, ", ")
}
