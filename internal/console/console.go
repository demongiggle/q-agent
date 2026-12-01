// Package console implements human menus and prompt-free automation commands.
package console

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
	"q-agent/internal/config"
)

const Help = `q-agent — Telegram agent and local configuration console

Human menus (require a terminal):
  q-agent models [--config FILE]
  q-agent config [--config FILE]
  q-agent login chatgpt [--config FILE]
  q-agent logout chatgpt [--config FILE]

Automation (never prompts; --json for machine-readable output):
  q-agent models show [--provider NAME | --all] [--config FILE] [--json]
  q-agent models list [--provider NAME] [--config FILE] [--json]
  q-agent models providers [--config FILE] [--json]
  q-agent models set-default --model NAME [--provider NAME] [--base-url URL]
                             [--thinking LEVEL] [--api-key-env NAME | --api-key-path FILE]
                             [--config FILE] [--json]
  q-agent models add --provider NAME --model NAME [--base-url URL]
                    [--thinking LEVEL] [--api-key-env NAME | --api-key-path FILE]
                    [--config FILE] [--json]
  q-agent models update --provider NAME [--model NAME] [--base-url URL]
                       [--thinking LEVEL] [--api-key-env NAME | --api-key-path FILE]
                       [--config FILE] [--json]
  q-agent models remove --provider NAME [--config FILE] [--json]
  q-agent models set ... (deprecated alias for set-default)
  q-agent config show|validate|check [--config FILE] [--json]
  q-agent config get KEY [--config FILE] [--json]
  q-agent config set KEY VALUE [--config FILE] [--json]

Runtime commands (non-interactive):
  q-agent serve [--config FILE]
  q-agent learning trigger|search [--config FILE] (question on stdin)
  q-agent learning frontier --chat-id ID [--topic-id ID] [--config FILE]
  q-agent learning status|pause|resume [--config FILE] (run ID on stdin)
  q-agent image build [--config FILE]
  q-agent update [--arch amd64|arm64]
  q-agent service install|print [--config FILE]
  q-agent version

Config defaults to ` + config.DefaultPath + `.
Configuration edits apply at the next start; these commands never restart the
service. Use --help for this command list.
`

type console struct {
	in          *bufio.Reader
	out, errOut io.Writer
	terminal    bool
	path        string
	json        bool
}

// Run returns false for legacy runtime commands, leaving their behavior intact.
func Run(args []string, in *os.File, out, errOut io.Writer) (bool, error) {
	return run(args, in, out, errOut, term.IsTerminal(int(in.Fd())))
}

func run(args []string, in io.Reader, out, errOut io.Writer, terminal bool) (bool, error) {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, err := fmt.Fprint(out, Help)
		return true, err
	}
	group := args[0]
	if group != "models" && group != "config" && group != "login" && group != "logout" {
		return false, nil
	}
	c := &console{in: bufio.NewReader(in), out: out, errOut: errOut, terminal: terminal, path: config.DefaultPath}
	rest, err := c.options(args[1:])
	if err != nil {
		return true, err
	}
	if group == "login" {
		if len(rest) > 0 && (rest[0] == "--help" || rest[0] == "-h") {
			_, err := fmt.Fprint(out, Help)
			return true, err
		}
		// Login is always interactive; it never has a menu or JSON mode.
		return true, c.login(rest)
	}
	if group == "logout" {
		if len(rest) > 0 && (rest[0] == "--help" || rest[0] == "-h") {
			_, err := fmt.Fprint(out, Help)
			return true, err
		}
		// Logout is always interactive; it never has a menu or JSON mode.
		return true, c.logout(rest)
	}
	if len(rest) > 0 && (rest[0] == "--help" || rest[0] == "-h" ||
		(len(rest) == 2 && (rest[1] == "--help" || rest[1] == "-h"))) {
		_, err := fmt.Fprint(out, Help)
		return true, err
	}
	if len(rest) == 0 {
		if c.json {
			return true, fmt.Errorf("--json requires an explicit action (for example %s show --json)", group)
		}
		if !c.terminal {
			return true, fmt.Errorf("%s requires an interactive terminal; use '%s show' or '%s set' for automation", group, group, group)
		}
		return true, c.menu(group)
	}
	return true, c.action(group, rest[0], rest[1:])
}

// Global console options can precede or follow the action. '--' protects literal
// keys/values such as a model name or string that happens to begin with '--'.
func (c *console) options(args []string) ([]string, error) {
	var rest []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return append(rest, args[i+1:]...), nil
		case arg == "--json":
			c.json = true
		case arg == "--config":
			i++
			if i == len(args) || args[i] == "" {
				return nil, fmt.Errorf("--config requires a file")
			}
			c.path = args[i]
		case strings.HasPrefix(arg, "--config="):
			c.path = strings.TrimPrefix(arg, "--config=")
			if c.path == "" {
				return nil, fmt.Errorf("--config requires a file")
			}
		default:
			rest = append(rest, arg)
		}
	}
	return rest, nil
}

func (c *console) action(group, action string, args []string) error {
	if group == "models" {
		return c.modelAction(action, args)
	}
	return c.configAction(action, args)
}
