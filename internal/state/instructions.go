package state

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"q-agent/internal/platform"
	"q-agent/internal/redaction"
	"q-agent/internal/trust"
)

// Instructions are confirmed chat settings. Digest, note eviction and history
// resets must never silently revoke a restriction.
type Instruction struct {
	Scope string `json:"scope"`
	Mode  string `json:"mode"`
	Text  string `json:"text,omitempty"`
}

type Instructions struct {
	Revision uint64        `json:"revision"`
	Rules    []Instruction `json:"rules"`
}

var ErrInstructions = errors.New("invalid or unavailable standing instructions")
var ErrInstructionConflict = errors.New("standing instructions changed, review the latest settings")

func (i Instruction) Valid() bool {
	switch i.Mode {
	case "offline_only":
		return i.Scope == "speech" && i.Text == ""
	case "disable":
		return slices.Contains([]string{"speech", "image", "web", "http"}, i.Scope) && i.Text == ""
	case "guidance":
		return slices.Contains([]string{"general", "speech", "image", "web", "http"}, i.Scope) &&
			len(i.Text) <= 384 && utf8.ValidString(i.Text) && strings.TrimSpace(i.Text) != "" &&
			!strings.Contains(i.Text, redaction.Marker) && !trust.Suspicious(i.Text) &&
			strings.IndexFunc(i.Text, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) < 0
	}
	return false
}

func (v Instructions) Has(scope, mode string) bool {
	return slices.ContainsFunc(v.Rules, func(i Instruction) bool { return i.Scope == scope && i.Mode == mode })
}

func (s *Store) instructionPath(m platform.Message) string {
	return filepath.Join(s.dir, "instructions", m.WorkspaceKey()+".json")
}

func (s *Store) loadInstructions(m platform.Message) (Instructions, error) {
	var v Instructions
	f, err := os.Open(s.instructionPath(m))
	if os.IsNotExist(err) {
		return v, nil
	}
	if err != nil {
		return v, ErrInstructions
	}
	defer f.Close()
	const max = 32 << 10
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || len(b) > max || json.Unmarshal(b, &v) != nil || v.Revision == 0 || v.Rules == nil || len(v.Rules) > 8 {
		return Instructions{}, ErrInstructions
	}
	for _, i := range v.Rules {
		if !i.Valid() {
			return Instructions{}, ErrInstructions
		}
	}
	return v, nil
}

func (s *Store) LoadInstructions(m platform.Message) (Instructions, error) {
	if m.ChatID <= 0 {
		return Instructions{}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadInstructions(m)
}

// ApplyInstruction checks the revision captured in the confirmation preview.
// Keep the revision even when the last rule is removed.
func (s *Store) ApplyInstruction(ctx context.Context, m platform.Message, revision uint64, i Instruction, remove bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.Platform != "telegram" || m.ChatID <= 0 || m.UserID != m.ChatID || !i.Valid() || (!remove && s.policy.ContainsSecret(i.Text)) {
		return ErrInstructions
	}
	v, err := s.loadInstructions(m)
	if err != nil {
		return err
	}
	if v.Revision != revision {
		return ErrInstructionConflict
	}
	index := slices.Index(v.Rules, i)
	if remove {
		if index < 0 {
			return ErrInstructionConflict
		}
		v.Rules = slices.Delete(v.Rules, index, index+1)
	} else {
		if index >= 0 || len(v.Rules) >= 8 {
			return ErrInstructions
		}
		v.Rules = append(v.Rules, i)
	}
	v.Revision++
	return s.atomic(s.instructionPath(m), v)
}
