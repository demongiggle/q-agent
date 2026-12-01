package console

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

func displayBaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[invalid URL]"
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return u.String()
}

func safeValues(values map[string]any) map[string]any {
	result := make(map[string]any, len(values))
	for key, value := range values {
		if key == "provider.base_url" || strings.HasPrefix(key, "providers.") && strings.HasSuffix(key, ".base_url") {
			if raw, ok := value.(string); ok && raw != "" {
				value = displayBaseURL(raw)
			}
		}
		if strings.HasPrefix(key, "mcp.servers.") && strings.HasSuffix(key, ".url") {
			// MCP endpoints are credential-free by validation; strip
			// userinfo defensively so display never leaks credentials.
			if raw, ok := value.(string); ok && raw != "" {
				if u, err := url.Parse(raw); err != nil {
					value = "[invalid URL]"
				} else {
					u.User = nil
					value = u.String()
				}
			}
		}
		result[key] = value
	}
	return result
}
func (c *console) output(value any) error {
	if c.json {
		return json.NewEncoder(c.out).Encode(value)
	}
	switch v := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			encoded, err := json.Marshal(v[key])
			if err != nil {
				return err
			}
			if _, err = fmt.Fprintf(c.out, "%s = %s\n", key, encoded); err != nil {
				return err
			}
		}
	case []string:
		for _, item := range v {
			if _, err := fmt.Fprintf(c.out, "%q\n", item); err != nil {
				return err
			}
		}
	default:
		return json.NewEncoder(c.out).Encode(value)
	}
	return nil
}
