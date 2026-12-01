package console

import (
	"fmt"
	"strings"

	"q-agent/internal/config"
)

func (c *console) load() (config.Config, error) {
	cfg, rep, err := config.LoadMigrated(c.path)
	if rep.Migrated {
		fmt.Fprintf(c.errOut, "migrated config (%s); backup: %s\n", strings.Join(rep.Changes, "; "), rep.Backup)
	}
	// TOML parser errors may quote input. Never print malformed config contents.
	if err != nil {
		return cfg, fmt.Errorf("cannot load configuration; check the file path, TOML syntax and values")
	}
	return cfg, nil
}

// check runs the offline configuration audit: errors for misused settings,
// warnings for deprecated settings. It reads the file as-is without
// migrating it, so deprecated keys are still visible. Warnings alone keep a
// zero exit; errors print the report and fail.
func (c *console) check() error {
	rep := config.Check(c.path)
	if c.json {
		if err := c.output(map[string]any{"valid": rep.Valid, "errors": rep.Errors, "warnings": rep.Warnings}); err != nil {
			return err
		}
	} else {
		for _, e := range rep.Errors {
			fmt.Fprintf(c.out, "error: %s\n", e)
		}
		for _, w := range rep.Warnings {
			fmt.Fprintf(c.out, "warning: %s\n", w)
		}
		switch {
		case rep.Valid && len(rep.Warnings) == 0:
			fmt.Fprintln(c.out, "configuration OK")
		case rep.Valid:
			fmt.Fprintf(c.out, "check passed with %d warning(s)\n", len(rep.Warnings))
		default:
			fmt.Fprintf(c.out, "check failed: %d error(s), %d warning(s)\n", len(rep.Errors), len(rep.Warnings))
		}
	}
	if !rep.Valid {
		return fmt.Errorf("configuration check failed: %d error(s)", len(rep.Errors))
	}
	return nil
}
func (c *console) save(changes map[string]any) error {
	if err := config.Update(c.path, changes); err != nil {
		return err
	}
	return c.output(map[string]any{"saved": true, "restart_required": true})
}

func (c *console) configAction(action string, args []string) error {
	if action == "set" {
		if len(args) != 2 {
			return fmt.Errorf("usage: q-agent config set KEY VALUE [--config FILE] [--json]")
		}
		value, err := config.ParseValue(args[0], args[1])
		if err != nil {
			return err
		}
		return c.save(map[string]any{args[0]: value})
	}
	allowed := map[string]int{"show": 0, "get": 1, "validate": 0, "check": 0}
	count, ok := allowed[action]
	if !ok {
		return fmt.Errorf("unknown config action %q; use --help", action)
	}
	if len(args) != count {
		return fmt.Errorf("config %s expects %d arguments; use --help", action, count)
	}
	if action == "check" {
		return c.check()
	}
	cfg, err := c.load()
	if err != nil {
		return err
	}
	switch action {
	case "validate":
		return c.output(map[string]any{"valid": true})
	case "get":
		values := safeValues(config.Values(cfg))
		value, ok := values[args[0]]
		if !ok {
			if hint := config.UnknownKeyHint(args[0]); hint != "" {
				return fmt.Errorf("unknown configuration key %q; %s", args[0], hint)
			}
			return fmt.Errorf("unknown configuration key %q", args[0])
		}
		if c.json {
			return c.output(value)
		}
		return c.output(map[string]any{args[0]: value})
	default:
		values := safeValues(config.Values(cfg))
		return c.output(values)
	}
}
