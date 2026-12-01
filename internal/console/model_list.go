package console

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"q-agent/internal/config"
	"q-agent/internal/llm"
)

func (c *console) showModels(args []string) error {
	fs := flag.NewFlagSet("models show", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", "", "provider")
	all := fs.Bool("all", false, "all")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("invalid models show options; use --help")
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("models show takes flags, not positional arguments")
	}
	if *provider != "" && *all {
		return fmt.Errorf("models show accepts either --provider NAME or --all, not both")
	}
	cfg, err := c.load()
	if err != nil {
		return err
	}
	values := safeValues(config.Values(cfg))
	if *all {
		filtered := map[string]any{}
		for k, v := range values {
			if strings.HasPrefix(k, "provider.") || strings.HasPrefix(k, "providers.") {
				filtered[k] = v
			}
		}
		return c.output(filtered)
	}
	if *provider != "" {
		if *provider == cfg.Provider.Name {
			return c.output(filterDefault(values))
		}
		if _, ok := cfg.Providers[*provider]; !ok {
			return fmt.Errorf("provider %q is not configured; use `models show --all` to list configured providers", *provider)
		}
		prefix := "providers." + *provider + "."
		filtered := map[string]any{}
		for k, v := range values {
			if strings.HasPrefix(k, prefix) {
				filtered[k] = v
			}
		}
		return c.output(filtered)
	}
	return c.output(filterDefault(values))
}

func filterDefault(values map[string]any) map[string]any {
	filtered := map[string]any{}
	for k, v := range values {
		if strings.HasPrefix(k, "provider.") {
			filtered[k] = v
		}
	}
	return filtered
}

func (c *console) listModelsDispatch(args []string) error {
	fs := flag.NewFlagSet("models list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	providerName := fs.String("provider", "", "provider")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("invalid models list options; use --help")
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("models list takes flags, not positional arguments")
	}
	cfg, err := c.load()
	if err != nil {
		return err
	}
	var selected config.Provider
	if *providerName == "" {
		selected = cfg.Provider
	} else {
		p, ok := cfg.ProviderByName(*providerName)
		if !ok {
			return fmt.Errorf("provider %q is not configured; use `models show --all` to list configured providers", *providerName)
		}
		selected = p
	}
	return c.listProviderModels(cfg, selected)
}

func (c *console) listModels(cfg config.Config) error {
	return c.listProviderModels(cfg, cfg.Provider)
}

func (c *console) listProviderModels(cfg config.Config, provider config.Provider) error {
	if provider.Name == "chatgpt" {
		p, err := llm.New(provider.Name, llm.Config{BaseURL: provider.BaseURL, ChatGPTOAuthPath: cfg.ChatGPT.OAuthPath, HTTP: &http.Client{Timeout: 15 * time.Second}})
		if err != nil {
			return fmt.Errorf("cannot initialize provider")
		}
		lister, ok := p.(llm.ModelLister)
		if !ok {
			return fmt.Errorf("provider does not support model listing")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models, err := lister.Models(ctx)
		if err != nil {
			return fmt.Errorf("cannot list provider models; check login, endpoint and connectivity (run `q-agent login chatgpt`)")
		}
		sort.Strings(models)
		if models == nil {
			models = []string{}
		}
		return c.output(models)
	}
	key, err := provider.APIKey()
	if err != nil {
		return fmt.Errorf("cannot read provider credential; check its reference and permissions")
	}
	if provider.Name != "ollama" && key == "" {
		return fmt.Errorf("provider credential is not available")
	}
	p, err := llm.New(provider.Name, llm.Config{BaseURL: provider.BaseURL, APIKey: key, HTTP: &http.Client{Timeout: 15 * time.Second}})
	if err != nil {
		return fmt.Errorf("cannot initialize provider")
	}
	lister, ok := p.(llm.ModelLister)
	if !ok {
		return fmt.Errorf("provider does not support model listing")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	models, err := lister.Models(ctx)
	if err != nil {
		return fmt.Errorf("cannot list provider models; check endpoint, credentials and connectivity")
	}
	sort.Strings(models)
	if models == nil {
		models = []string{}
	}
	return c.output(models)
}

func (c *console) modelAction(action string, args []string) error {
	switch action {
	case "set":
		return c.setModelsDeprecated(args)
	case "set-default":
		return c.setDefaultModels(args)
	case "add":
		return c.addProvider(args)
	case "update":
		return c.updateProvider(args)
	case "remove":
		return c.removeProvider(args)
	case "show":
		return c.showModels(args)
	case "list":
		return c.listModelsDispatch(args)
	case "providers":
		if len(args) != 0 {
			return fmt.Errorf("models providers expects no arguments; use --help")
		}
		return c.output(llm.Names())
	default:
		return fmt.Errorf("unknown models action %q; use --help", action)
	}
}
