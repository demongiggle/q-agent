package config

import (
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// HTTPEndpoint grants one requester access to one fixed route. Never
// accept a destination or credential reference from tool arguments.
type HTTPEndpoint struct {
	URL       string   `toml:"url"`
	ChatID    int64    `toml:"chat_id"`
	TopicID   int64    `toml:"topic_id"`
	UserID    int64    `toml:"user_id"`
	Methods   []string `toml:"methods"`
	QueryKeys []string `toml:"query_keys"`
	BearerEnv string   `toml:"bearer_env"`
}

var apiName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
var apiKey = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,31}$`)
var apiEnv = regexp.MustCompile(`^Q_AGENT_HTTP_[A-Z0-9_]{1,64}_TOKEN$`)
var apiHost = regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,62}\.)+[a-z][a-z0-9-]{1,62}$`)
var apiPath = regexp.MustCompile(`^/[a-zA-Z0-9_./~-]*$`)

func (e HTTPEndpoint) Valid(name string) bool {
	u, err := url.Parse(e.URL)
	if err != nil || len(e.URL) > 256 || u.Scheme != "https" || u.User != nil || !apiHost.MatchString(u.Host) || strings.HasSuffix(u.Host, ".localhost") || strings.HasSuffix(u.Host, ".local") || !apiPath.MatchString(u.Path) || e.URL != "https://"+u.Host+u.Path {
		return false
	}
	for part := range strings.SplitSeq(u.Path, "/") {
		if part == ".." || part == "." {
			return false
		}
	}
	if !apiName.MatchString(name) || e.ChatID == 0 || e.UserID <= 0 || e.TopicID < 0 || e.ChatID > 0 && e.UserID != e.ChatID || len(e.Methods) == 0 || len(e.Methods) > 6 || len(e.QueryKeys) > 8 || e.BearerEnv != "" && !apiEnv.MatchString(e.BearerEnv) {
		return false
	}
	for i, m := range e.Methods {
		if !slices.Contains([]string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"}, m) || slices.Contains(e.Methods[:i], m) {
			return false
		}
	}
	for i, k := range e.QueryKeys {
		if !apiKey.MatchString(k) || slices.Contains(e.QueryKeys[:i], k) {
			return false
		}
	}
	return true
}

func validateHTTPAPI(c Config) error {
	if len(c.HTTPAPI) > 16 {
		return errors.New("at most 16 http_api endpoints")
	}
	for name, e := range c.HTTPAPI {
		if !e.Valid(name) {
			return errors.New("invalid http_api endpoint, scope, methods, query keys or bearer_env")
		}
	}
	return nil
}
