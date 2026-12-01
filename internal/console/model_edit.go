package console

import (
	"flag"
	"fmt"
	"io"

	"q-agent/internal/config"
)

func parseModelFlags(action string, args []string) (map[string]*string, *flag.FlagSet, error) {
	fs := flag.NewFlagSet("models "+action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fields := map[string]*string{}
	for _, name := range []string{"provider", "model", "base-url", "thinking", "api-key-env", "api-key-path"} {
		fields[name] = fs.String(name, "", name)
	}
	if err := fs.Parse(args); err != nil {
		return nil, nil, fmt.Errorf("invalid models %s options; use --help", action)
	}
	if fs.NArg() != 0 {
		return nil, nil, fmt.Errorf("models %s takes flags, not positional arguments", action)
	}
	return fields, fs, nil
}

func modelFlagChanges(fields map[string]*string, fs *flag.FlagSet, prefix string) map[string]any {
	changes := map[string]any{}
	names := map[string]string{"provider": "name", "model": "model", "base-url": "base_url", "thinking": "thinking", "api-key-env": "api_key_env", "api-key-path": "api_key_path"}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "provider" && prefix != "provider." {
			// Provider flag selects the table for add/update/remove; not a field.
			return
		}
		changes[prefix+names[f.Name]] = *fields[f.Name]
	})
	return changes
}

func clearOtherCredential(changes map[string]any, prefix string) {
	if _, ok := changes[prefix+"api_key_env"]; ok {
		if _, both := changes[prefix+"api_key_path"]; !both {
			changes[prefix+"api_key_path"] = ""
		}
	}
	if _, ok := changes[prefix+"api_key_path"]; ok {
		if _, both := changes[prefix+"api_key_env"]; !both {
			changes[prefix+"api_key_env"] = ""
		}
	}
}

func (c *console) setDefaultModels(args []string) error {
	fields, fs, err := parseModelFlags("set-default", args)
	if err != nil {
		return err
	}
	_ = fields
	changes := modelFlagChanges(fields, fs, "provider.")
	if len(changes) == 0 {
		return fmt.Errorf("models set-default requires at least one setting; use --model NAME")
	}
	cfg, err := c.load()
	if err != nil {
		return err
	}
	if name, ok := changes["provider.name"]; ok && name != cfg.Provider.Name {
		if !config.ValidProviderAdapter(name.(string)) {
			return fmt.Errorf("unknown provider %q", name)
		}
		if _, dup := cfg.Providers[name.(string)]; dup {
			return fmt.Errorf("providers.%s already exists as an extra; remove it first or choose another default", name)
		}
		if model, ok := changes["provider.model"]; !ok || model == "" {
			return fmt.Errorf("changing provider also requires --model NAME")
		}
		// Do not carry another provider's endpoint or credential across providers.
		for _, key := range []string{"base_url", "api_key_env", "api_key_path", "thinking"} {
			full := "provider." + key
			if _, ok := changes[full]; !ok {
				changes[full] = ""
			}
		}
	}
	clearOtherCredential(changes, "provider.")
	return c.save(changes)
}

func (c *console) addProvider(args []string) error {
	fields, fs, err := parseModelFlags("add", args)
	if err != nil {
		return err
	}
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	name := *fields["provider"]
	if !visited["provider"] || name == "" {
		return fmt.Errorf("models add requires --provider NAME and --model NAME")
	}
	if !config.ValidProviderAdapter(name) {
		return fmt.Errorf("unknown provider %q", name)
	}
	model := ""
	if visited["model"] {
		model = *fields["model"]
	}
	if !visited["model"] || model == "" {
		return fmt.Errorf("models add requires --provider NAME and --model NAME")
	}
	cfg, err := c.load()
	if err != nil {
		return err
	}
	if name == cfg.Provider.Name {
		return fmt.Errorf("providers.%s duplicates the default provider; use models set-default to change the default", name)
	}
	if _, exists := cfg.Providers[name]; exists {
		return fmt.Errorf("provider %q already exists; use models update to edit it", name)
	}
	if visited["api-key-env"] && visited["api-key-path"] && *fields["api-key-env"] != "" && *fields["api-key-path"] != "" {
		return fmt.Errorf("provider.api_key_env and provider.api_key_path are mutually exclusive")
	}
	if name == "chatgpt" && ((visited["api-key-env"] && *fields["api-key-env"] != "") || (visited["api-key-path"] && *fields["api-key-path"] != "")) {
		return fmt.Errorf("provider chatgpt uses ChatGPT OAuth (q-agent login chatgpt); clear api_key_env and api_key_path")
	}
	changes := map[string]any{}
	prefix := "providers." + name + "."
	if visited["model"] {
		changes[prefix+"model"] = *fields["model"]
	}
	for _, flagName := range []string{"base-url", "thinking", "api-key-env", "api-key-path"} {
		if visited[flagName] {
			suffix := map[string]string{"base-url": "base_url", "thinking": "thinking", "api-key-env": "api_key_env", "api-key-path": "api_key_path"}[flagName]
			// Skip empty clears on add to keep the new table minimal; empty means default.
			if *fields[flagName] == "" {
				continue
			}
			changes[prefix+suffix] = *fields[flagName]
		}
	}
	if len(changes) == 0 {
		return fmt.Errorf("models add requires --provider NAME and --model NAME")
	}
	return c.save(changes)
}

func (c *console) updateProvider(args []string) error {
	fields, fs, err := parseModelFlags("update", args)
	if err != nil {
		return err
	}
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	name := *fields["provider"]
	if !visited["provider"] || name == "" {
		return fmt.Errorf("models update requires --provider NAME and at least one setting")
	}
	cfg, err := c.load()
	if err != nil {
		return err
	}
	if name == cfg.Provider.Name && !func() bool { _, ok := cfg.Providers[name]; return ok }() {
		return fmt.Errorf("provider %q is the default provider; use models set-default to change it", name)
	}
	if _, ok := cfg.Providers[name]; !ok {
		return fmt.Errorf("provider %q is not configured as an extra; use models add to create it", name)
	}
	prefix := "providers." + name + "."
	changes := map[string]any{}
	for _, flagName := range []string{"model", "base-url", "thinking", "api-key-env", "api-key-path"} {
		if visited[flagName] {
			suffix := map[string]string{"model": "model", "base-url": "base_url", "thinking": "thinking", "api-key-env": "api_key_env", "api-key-path": "api_key_path"}[flagName]
			val := *fields[flagName]
			if flagName == "model" && val == "" {
				return fmt.Errorf("provider.model is required")
			}
			changes[prefix+suffix] = val
		}
	}
	if len(changes) == 0 {
		return fmt.Errorf("models update requires --provider NAME and at least one setting")
	}
	clearOtherCredential(changes, prefix)
	return c.save(changes)
}

func (c *console) removeProvider(args []string) error {
	fs := flag.NewFlagSet("models remove", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("provider", "", "provider")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("invalid models remove options; use --help")
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("models remove takes flags, not positional arguments")
	}
	visited := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "provider" {
			visited = true
		}
	})
	if !visited || *name == "" {
		return fmt.Errorf("models remove requires --provider NAME")
	}
	if err := config.RemoveProvider(c.path, *name); err != nil {
		return err
	}
	return c.output(map[string]any{"saved": true, "restart_required": true})
}

func (c *console) setModelsDeprecated(args []string) error {
	fields, fs, err := parseModelFlags("set", args)
	if err != nil {
		return err
	}
	_ = fields
	changes := modelFlagChanges(fields, fs, "provider.")
	if len(changes) == 0 {
		return fmt.Errorf("models set requires at least one setting; use --model NAME")
	}
	cfg, err := c.load()
	if err != nil {
		return err
	}
	if name, ok := changes["provider.name"]; ok && name != cfg.Provider.Name {
		if model, ok := changes["provider.model"]; !ok || model == "" {
			return fmt.Errorf("changing provider also requires --model NAME")
		}
		// Do not carry another provider's endpoint or credential across providers.
		for _, key := range []string{"base_url", "api_key_env", "api_key_path", "thinking"} {
			full := "provider." + key
			if _, ok := changes[full]; !ok {
				changes[full] = ""
			}
		}
	}
	// Selecting one credential source clears the other unless both were explicitly
	// supplied, in which case ordinary configuration validation rejects it.
	clearOtherCredential(changes, "provider.")
	fmt.Fprintln(c.errOut, "warning: `models set` is deprecated; use `models set-default` to change the default or `models add`/`models update` for extra providers")
	return c.save(changes)
}
