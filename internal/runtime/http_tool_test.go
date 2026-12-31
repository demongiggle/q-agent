package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"q-agent/internal/config"
	"q-agent/internal/localtools"
)

const fixtureToken = "mock-credential-1234"

func apiFixture(t *testing.T, h http.HandlerFunc) (*uploadTools, *confirmSink) {
	t.Helper()
	u := uploadFixture(t)
	s := &confirmSink{}
	u.runtime.Sink = s
	e := config.HTTPEndpoint{URL: "https://example.com/reports", ChatID: u.owner.ChatID, UserID: u.owner.UserID, TopicID: u.owner.TopicID, Methods: []string{"GET", "POST"}, QueryKeys: []string{"day"}, BearerEnv: "Q_AGENT_HTTP_TEST_TOKEN"}
	t.Setenv(e.BearerEnv, fixtureToken)
	u.runtime.Config.HTTPAPI = map[string]config.HTTPEndpoint{"reports": e}
	server := httptest.NewTLSServer(h)
	t.Cleanup(server.Close)
	tr := server.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "example.com:443" {
			t.Errorf("unexpected destination %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
	tr.DisableKeepAlives = true
	u.api.transport = tr
	return u, s
}

func TestHTTPAPIReadAndDiscovery(t *testing.T) {
	var calls atomic.Int32
	u, _ := apiFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/reports" || r.URL.Query().Get("day") != "週一" || r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+fixtureToken {
			t.Error("unexpected request")
		}
		w.Header().Set("Location", "http://127.0.0.1/")
		w.Header().Set("Set-Cookie", "sensitive")
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(307)
		fmt.Fprint(w, `{"ok":true,"token":"secretvalue","echo":"mock-credential-\u0031234"}`)
	})
	d := &discoveryTools{learningTools: &learningTools{base: &taskTools{viewTools: &viewTools{uploadTools: u}}, runtime: u.runtime, owner: u.owner}}
	if hasTool(d.Schemas(), httpToolName) {
		t.Fatal("should be deferred")
	}
	found, err := d.Execute(t.Context(), discoveryCall(toolSearchName, `{"query":"http_request"}`))
	must(t, err)
	if !strings.Contains(found, "reports") || strings.Contains(found, "example.com") || strings.Contains(found, "TOKEN") {
		t.Fatal(found)
	}
	d.Schemas()
	out, err := d.Execute(t.Context(), discoveryCall(toolInvokeName, `{"name":"http_request","arguments":{"endpoint":"reports","method":"GET","query":{"day":"週一"}}}`))
	must(t, err)
	if calls.Load() != 1 || !strings.Contains(out, "307") || !strings.Contains(out, "Retry-After") || !strings.Contains(out, "ok") || strings.Contains(out, "secretvalue") || strings.Contains(out, "credential") || strings.Contains(out, "sensitive") || strings.Contains(out, "127.0.0.1") {
		t.Fatal(out, calls.Load())
	}
}

func TestHTTPAPIScope(t *testing.T) {
	u, _ := apiFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected dispatch") })
	deny := func(raw string) {
		t.Helper()
		if _, err := u.Execute(t.Context(), discoveryCall(httpToolName, raw)); err == nil {
			t.Fatal(raw)
		}
	}
	const valid = `{"endpoint":"reports","method":"GET"}`
	for _, raw := range []string{`{"endpoint":"other","method":"GET"}`, `{"endpoint":"reports","method":"DELETE"}`, `{"endpoint":"reports","method":"GET","json":{}}`, `{"endpoint":"reports","method":"GET","query":{"key":"x"}}`, `{"endpoint":"reports","method":"GET","url":"https://other.example/"}`, `{"endpoint":"reports","method":"GET","timeout_seconds":20}`, `{"endpoint":"reports","method":"POST","json":{"password":"x"}}`} {
		deny(raw)
	}
	original := u.owner
	for i := range 4 {
		u.owner = original
		u.interactive = i != 3
		switch i {
		case 0:
			u.owner.ChatID = -20
		case 1:
			u.owner.TopicID++
		case 2:
			u.owner.UserID++
		}
		if hasTool(u.Schemas(), httpToolName) {
			t.Fatal("scope leaked")
		}
		deny(valid)
	}
	u.owner = original
	u.interactive = true
	t.Setenv("Q_AGENT_HTTP_TEST_TOKEN", "")
	deny(valid)
}

func TestHTTPAPIWrite(t *testing.T) {
	for _, mode := range []string{"approve", "reject", "cancel", "uncertain"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			u, sink := apiFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				body, _ := io.ReadAll(r.Body)
				if r.Method != "POST" || string(body) != `{"item":"tea"}` || r.Header.Get("Content-Type") != "application/json" {
					t.Error("wrong write")
				}
				if mode == "uncertain" {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(201)
			})
			r, m := u.runtime, u.owner
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r.active = map[string]task{m.WorkspaceKey(): {parent: t.Context(), ctx: ctx, cancel: cancel, user: m.UserID, topic: m.TopicID, updateID: m.UpdateID}}
			call := discoveryCall(httpToolName, `{"endpoint":"reports","method":"POST","json":{"item":"tea"}}`)
			done := make(chan struct{})
			var out string
			var err error
			go func() { defer close(done); out, err = u.Execute(ctx, call) }()
			waitQuestion(t, r, m)
			if calls.Load() != 0 || !strings.Contains(sink.text, "tea") || strings.Contains(sink.text, fixtureToken) {
				t.Fatal("bad preview")
			}
			click := m
			click.CallbackID = "click"
			click.CallbackData = sink.keyboard.Rows[0][0].Data
			wrong := click
			wrong.UserID++
			must(t, r.handleCallback(ctx, wrong))
			if calls.Load() != 0 {
				t.Fatal("unauthorized write")
			}
			switch mode {
			case "cancel":
				cancel()
			case "reject":
				click.CallbackData = sink.keyboard.Rows[0][1].Data
				must(t, r.handleCallback(ctx, click))
			default:
				must(t, r.handleCallback(ctx, click))
				must(t, r.handleCallback(ctx, click))
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("stuck")
			}
			switch mode {
			case "cancel":
				if !errors.Is(err, context.Canceled) || calls.Load() != 0 {
					t.Fatal(err)
				}
			case "reject":
				if err != nil || !strings.Contains(out, "not approved") || calls.Load() != 0 {
					t.Fatal(out, err)
				}
			case "approve":
				if err != nil || calls.Load() != 1 || !strings.Contains(out, "201") {
					t.Fatal(out, err)
				}
			case "uncertain":
				if err == nil || !strings.Contains(err.Error(), "unknown") || calls.Load() != 1 {
					t.Fatal(err)
				}
			}
			if _, err := u.Execute(t.Context(), call); err == nil || calls.Load() > 1 {
				t.Fatal("repeat write")
			}
		})
	}
}

func TestHTTPAPIResponseLimits(t *testing.T) {
	u, _ := apiFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("day") {
		case "slow":
			<-r.Context().Done()
		case "big":
			fmt.Fprint(w, strings.Repeat("x", 70000))
		default:
			w.WriteHeader(429)
			fmt.Fprint(w, strings.Repeat("茶", 4000))
		}
	})
	for _, day := range []string{"slow", "big", "normal"} {
		raw := fmt.Sprintf(`{"endpoint":"reports","method":"GET","query":{"day":"%s"},"timeout_seconds":1}`, day)
		out, err := u.Execute(t.Context(), discoveryCall(httpToolName, raw))
		if day == "slow" {
			if err == nil || strings.Contains(err.Error(), fixtureToken) {
				t.Fatal(err)
			}
			continue
		}
		if err != nil || len(out) > localtools.OutputLimit || !json.Valid([]byte(out)) || !strings.Contains(out, `"truncated":true`) || day == "normal" && !strings.Contains(out, "429") {
			t.Fatal(err, len(out))
		}
	}
}
