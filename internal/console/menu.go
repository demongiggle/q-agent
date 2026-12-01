package console

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"q-agent/internal/config"
)

func (c *console) prompt(label string) (string, error) {
	if _, err := fmt.Fprint(c.out, label); err != nil {
		return "", err
	}
	text, err := c.in.ReadString('\n')
	// EOF never submits a partially typed answer or confirmation.
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(text), nil
}
func (c *console) menu(group string) error {
	for {
		if _, err := fmt.Fprintf(c.out, "\nq-agent %s — saved configuration (not live service status)\n", group); err != nil {
			return err
		}
		if group == "models" {
			if err := c.action(group, "show", []string{"--all"}); err != nil {
				return err
			}
		} else if err := c.action(group, "show", nil); err != nil {
			return err
		}
		choices := "1) Edit a setting  2) Validate  0) Exit\n"
		if group == "models" {
			choices = "1) Set default provider/model  2) Manage extra providers  3) List models for a provider  4) Supported providers  0) Exit\n"
		}
		fmt.Fprint(c.out, choices)
		choice, err := c.prompt("> ")
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch choice {
		case "0", "q", "quit", "\x1b":
			return nil
		case "1":
			if group == "models" {
				err = c.editDefaultModels()
			} else {
				err = c.editConfig()
			}
		case "2":
			if group == "models" {
				err = c.manageExtras()
			} else {
				err = c.action(group, "validate", nil)
			}
		case "3":
			if group == "models" {
				err = c.listModelsInteractive()
			} else {
				err = fmt.Errorf("choose 0, 1 or 2")
			}
		case "4":
			if group == "models" {
				err = c.action(group, "providers", nil)
			} else {
				err = fmt.Errorf("choose 0, 1 or 2")
			}
		default:
			err = fmt.Errorf("choose one of the listed actions")
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			fmt.Fprintln(c.errOut, err)
		}
	}
}
func (c *console) confirm(changes map[string]any) error {
	fmt.Fprintln(c.out, "Proposed changes:")
	if err := c.output(safeValues(changes)); err != nil {
		return err
	}
	answer, err := c.prompt("Save for the next service start? [y/N] ")
	if err != nil {
		return err
	}
	if strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes") {
		return c.save(changes)
	}
	_, err = fmt.Fprintln(c.out, "Cancelled; no changes saved.")
	return err
}
func (c *console) editConfig() error {
	key, err := c.prompt("Setting key (for example limits.max_steps; blank cancels): ")
	if err != nil {
		return err
	}
	if key == "" {
		return nil
	}
	if !config.IsValidKey(key) {
		if hint := config.UnknownKeyHint(key); hint != "" {
			return fmt.Errorf("unknown configuration key %q; %s", key, hint)
		}
		return fmt.Errorf("unknown configuration key %q", key)
	}
	text, err := c.prompt("New value (strings as text; other values as TOML): ")
	if err != nil {
		return err
	}
	value, err := config.ParseValue(key, text)
	if err != nil {
		return err
	}
	return c.confirm(map[string]any{key: value})
}
