package console

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"q-agent/internal/config"
)

func (c *console) editModels() error {
	return c.editDefaultModels()
}

func (c *console) editDefaultModels() error {
	cfg, err := c.load()
	if err != nil {
		return err
	}
	name, err := c.prompt(fmt.Sprintf("Provider [%s] (ollama/openai/opencode-go/chatgpt): ", cfg.Provider.Name))
	if err != nil {
		return err
	}
	if name == "" {
		name = cfg.Provider.Name
	}
	current := cfg.Provider.Model
	if name != cfg.Provider.Name {
		current = ""
	}
	model, err := c.prompt(fmt.Sprintf("Model [%s]: ", current))
	if err != nil {
		return err
	}
	if model == "" {
		model = current
	}
	if model == "" {
		return fmt.Errorf("model is required")
	}
	changes := map[string]any{"provider.name": name, "provider.model": model}
	if name != cfg.Provider.Name {
		for _, key := range []string{"base_url", "api_key_env", "api_key_path", "thinking"} {
			changes["provider."+key] = ""
		}
	}
	for _, key := range []string{"base_url", "thinking"} {
		value, err := c.prompt(key + " (Enter keeps current/default; '-' clears): ")
		if err != nil {
			return err
		}
		if value == "-" {
			changes["provider."+key] = ""
		} else if value != "" {
			changes["provider."+key] = value
		}
	}
	return c.confirm(changes)
}

func (c *console) manageExtras() error {
	for {
		cfg, err := c.load()
		if err != nil {
			return err
		}
		names := make([]string, 0, len(cfg.Providers))
		for name := range cfg.Providers {
			names = append(names, name)
		}
		sort.Strings(names)
		summary := "(none)"
		if len(names) > 0 {
			summary = strings.Join(names, ", ")
		}
		fmt.Fprintf(c.out, "Default: %s (model %s)\nExtra providers: %s\n", cfg.Provider.Name, cfg.Provider.Model, summary)
		fmt.Fprint(c.out, "1) Add extra provider  2) Edit extra provider  3) Remove extra provider  0) Back\n")
		choice, err := c.prompt("> ")
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch choice {
		case "0", "q", "quit", "\x1b", "b", "back":
			return nil
		case "1":
			if err := c.addExtraInteractive(); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				fmt.Fprintln(c.errOut, err)
			}
		case "2":
			if err := c.editExtraInteractive(); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				fmt.Fprintln(c.errOut, err)
			}
		case "3":
			if err := c.removeExtraInteractive(); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				fmt.Fprintln(c.errOut, err)
			}
		default:
			fmt.Fprintln(c.errOut, fmt.Errorf("choose one of the listed actions"))
		}
	}
}

func (c *console) addExtraInteractive() error {
	cfg, err := c.load()
	if err != nil {
		return err
	}
	name, err := c.prompt("Extra provider name (ollama/openai/opencode-go/chatgpt; blank cancels): ")
	if err != nil {
		return err
	}
	if name == "" {
		return nil
	}
	if !config.ValidProviderAdapter(name) {
		return fmt.Errorf("unknown provider %q", name)
	}
	if name == cfg.Provider.Name {
		return fmt.Errorf("providers.%s duplicates the default provider; use menu 1 to change the default", name)
	}
	if _, exists := cfg.Providers[name]; exists {
		return fmt.Errorf("provider %q already exists; choose edit instead", name)
	}
	model, err := c.prompt("Model (required): ")
	if err != nil {
		return err
	}
	if model == "" {
		return fmt.Errorf("model is required")
	}
	changes := map[string]any{"providers." + name + ".model": model}
	for _, key := range []string{"base_url", "thinking"} {
		value, err := c.prompt(key + " (Enter uses default; '-' leaves empty): ")
		if err != nil {
			return err
		}
		if value != "" && value != "-" {
			changes["providers."+name+"."+key] = value
		}
	}
	if name != "chatgpt" {
		cred, err := c.prompt("Credential: api_key_env variable name, or path for api_key_path (Enter skips; '-' leaves empty): ")
		if err != nil {
			return err
		}
		if cred != "" && cred != "-" {
			// Heuristic: values containing a slash or dot look like paths.
			if strings.Contains(cred, "/") || strings.Contains(cred, ".") {
				changes["providers."+name+".api_key_path"] = cred
			} else {
				changes["providers."+name+".api_key_env"] = cred
			}
		}
	}
	return c.confirm(changes)
}

func (c *console) editExtraInteractive() error {
	cfg, err := c.load()
	if err != nil {
		return err
	}
	name, err := c.prompt("Extra provider to edit (blank cancels): ")
	if err != nil {
		return err
	}
	if name == "" {
		return nil
	}
	current, ok := cfg.Providers[name]
	if !ok {
		if name == cfg.Provider.Name {
			return fmt.Errorf("provider %q is the default provider; use menu 1 to change it", name)
		}
		return fmt.Errorf("provider %q is not configured as an extra", name)
	}
	// Ensure the adapter name is visible even when the table omits it.
	current.Name = name
	model, err := c.prompt(fmt.Sprintf("Model [%s]: ", current.Model))
	if err != nil {
		return err
	}
	changes := map[string]any{}
	prefix := "providers." + name + "."
	if model != "" {
		changes[prefix+"model"] = model
	}
	for _, key := range []string{"base_url", "thinking"} {
		currentVal := ""
		if key == "base_url" {
			currentVal = displayBaseURL(current.BaseURL)
		} else {
			currentVal = current.Thinking
		}
		value, err := c.prompt(fmt.Sprintf("%s [%s] (Enter keeps; '-' clears): ", key, currentVal))
		if err != nil {
			return err
		}
		if value == "-" {
			changes[prefix+key] = ""
		} else if value != "" {
			changes[prefix+key] = value
		}
	}
	if name != "chatgpt" {
		currentCred := current.APIKeyEnv
		if current.APIKeyPath != "" {
			currentCred = "path:" + current.APIKeyPath
		}
		cred, err := c.prompt(fmt.Sprintf("Credential [%s] (Enter keeps; '-' clears both; variable name for env, path for file): ", currentCred))
		if err != nil {
			return err
		}
		if cred == "-" {
			changes[prefix+"api_key_env"] = ""
			changes[prefix+"api_key_path"] = ""
		} else if cred != "" {
			if strings.Contains(cred, "/") || strings.Contains(cred, ".") {
				changes[prefix+"api_key_path"] = cred
				changes[prefix+"api_key_env"] = ""
			} else {
				changes[prefix+"api_key_env"] = cred
				changes[prefix+"api_key_path"] = ""
			}
		}
	}
	if len(changes) == 0 {
		return fmt.Errorf("no changes entered")
	}
	return c.confirm(changes)
}

func (c *console) removeExtraInteractive() error {
	name, err := c.prompt("Extra provider to remove (blank cancels): ")
	if err != nil {
		return err
	}
	if name == "" {
		return nil
	}
	cfg, err := c.load()
	if err != nil {
		return err
	}
	if _, ok := cfg.Providers[name]; !ok {
		if name == cfg.Provider.Name {
			return fmt.Errorf("provider %q is the default provider; it cannot be removed", name)
		}
		return fmt.Errorf("provider %q is not configured as an extra", name)
	}
	answer, err := c.prompt(fmt.Sprintf("Remove extra provider %q for the next service start? [y/N] ", name))
	if err != nil {
		return err
	}
	if !strings.EqualFold(answer, "y") && !strings.EqualFold(answer, "yes") {
		_, err = fmt.Fprintln(c.out, "Cancelled; no changes saved.")
		return err
	}
	if err := config.RemoveProvider(c.path, name); err != nil {
		return err
	}
	return c.output(map[string]any{"saved": true, "restart_required": true})
}

func (c *console) listModelsInteractive() error {
	cfg, err := c.load()
	if err != nil {
		return err
	}
	names := []string{cfg.Provider.Name}
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	name, err := c.prompt(fmt.Sprintf("Provider [%s] (blank uses default; available: %s): ", cfg.Provider.Name, strings.Join(names, ", ")))
	if err != nil {
		return err
	}
	if name == "" {
		name = cfg.Provider.Name
	}
	selected, ok := cfg.ProviderByName(name)
	if !ok {
		return fmt.Errorf("provider %q is not configured", name)
	}
	return c.listProviderModels(cfg, selected)
}
