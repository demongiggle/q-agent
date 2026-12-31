package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestHTTPAPIConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	const valid = `[telegram]
allowed_users=[12]
[http_api.reports]
url="https://example.com/reports"
chat_id=12
user_id=12
methods=["GET","POST"]
query_keys=["day"]
bearer_env="Q_AGENT_HTTP_REPORTS_TOKEN"
`
	writeConfig(t, p, valid)
	c, err := Load(p)
	if err != nil || len(c.HTTPAPI) != 1 {
		t.Fatal(err)
	}
	for _, url := range []string{"http://example.com/a", "https://127.0.0.1/a", "https://[::1]/", "https://user@host.example/a", "https://169.254.169.254/", "https://api.local/a", "https://example.com:443/a", "https://example.com/a/../b", "https://example.com/a?q=secret", "https://example.com/%2e", "https://example.com/a#x"} {
		writeConfig(t, p, strings.Replace(valid, "https://example.com/reports", url, 1))
		if _, err := Load(p); err == nil {
			t.Fatal(url)
		}
	}
	for before, after := range map[string]string{"GET": "CONNECT", "user_id=12": "user_id=13", "Q_AGENT_HTTP_REPORTS_TOKEN": "TELEGRAM_BOT_TOKEN", "day": "bad key"} {
		writeConfig(t, p, strings.Replace(valid, before, after, 1))
		if _, err := Load(p); err == nil {
			t.Fatal(after)
		}
	}
}
