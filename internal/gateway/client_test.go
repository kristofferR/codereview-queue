package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAgentClientIsScopedAndFailsClosed(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("X-CRQ-Client") != "1" || r.Header.Get("Cookie") != "" {
			t.Error("gateway received unexpected credentials")
		}
		switch calls.Add(1) {
		case 1:
			if r.URL.Path != "/api/gateway/agent/inspect" || r.URL.RawQuery != "pr=7&repo=o%2Fr" {
				t.Error("incorrect agent read")
			}
			w.Header().Set("X-CRQ-Agent", "1")
			fmt.Fprint(w, `{"ok":true}`)
		case 2:
			b, _ := io.ReadAll(r.Body)
			if r.Method != "POST" || r.URL.Path != "/api/gateway/agent/verify" || string(b) != `{"repo":"o/r"}` {
				t.Error("incorrect agent write")
			}
			w.Header().Set("X-CRQ-Agent", "1")
			http.Redirect(w, r, "/redirect", http.StatusTemporaryRedirect)
		case 3:
			fmt.Fprint(w, `{"ok":true}`) // missing gateway confirmation
		case 4, 5:
			w.Header().Set("X-CRQ-Agent", "restarting")
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Error("unexpected retry, redirect or operation")
		}
	}))
	defer srv.Close()
	for endpoint, token := range map[string]string{srv.URL: "", "http://127.0.0.1:7777": "fixture"} {
		if _, err := NewClient(endpoint, token, true); err == nil {
			t.Fatalf("accepted %s with token %q", endpoint, token)
		}
	}
	g, err := NewClient(srv.URL, "fixture", true)
	if err != nil {
		t.Fatal(err)
	}
	g.transport = srv.Client().Transport.(*http.Transport).Clone()
	defer g.CloseIdleConnections()
	for i, tc := range []struct {
		method, path string
		status       int // zero requires a transport error
	}{
		{"GET", "/api/agent/inspect?pr=7&repo=o%2Fr", http.StatusOK},
		{"POST", "/api/agent/verify", 0},
		{"GET", "/api/agent/wait", 0},
		{"GET", "/api/agent/wait", http.StatusServiceUnavailable},
		{"POST", "/api/agent", 0},
		{"POST", "/api/event", 0},
	} {
		var body io.Reader
		if tc.method == "POST" {
			body = strings.NewReader(`{"repo":"o/r"}`)
		}
		req, err := http.NewRequestWithContext(t.Context(), tc.method, "http://crq"+tc.path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Cookie", "never-forward")
		resp, err := g.RoundTrip(req)
		if resp != nil {
			resp.Body.Close()
		}
		if (err == nil) != (tc.status != 0) || (err == nil && resp.StatusCode != tc.status) || req.Header.Get("Authorization") != "" {
			t.Fatalf("exchange %d: %v", i, err)
		}
	}
	if calls.Load() != 5 {
		t.Fatal("wrong request count", calls.Load())
	}
}

// What a client sends is what the writer behind the gateway gets.
func TestClientReachesTheWriter(t *testing.T) {
	writer := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/private" {
			http.Error(w, "not from here", http.StatusForbidden)
			return
		}
		fmt.Fprintf(w, "%s %s %s", r.Method, r.URL.RequestURI(), body)
	})
	srv := httptest.NewTLSServer(New(Options{Addr: "127.0.0.1:1", Token: "fixture", Writer: writer}).Handler())
	defer srv.Close()
	c, err := NewClient(srv.URL, "fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	c.transport = srv.Client().Transport.(*http.Transport).Clone()
	defer c.CloseIdleConnections()
	ask := func(method, path, body string) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), method, "http://crq"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}
	if code, got := ask("PUT", "/api/repos?repo=o%2Fr", "{}"); code != http.StatusOK || got != "PUT /api/repos?repo=o%2Fr {}" {
		t.Fatalf("%d %s", code, got)
	}
	// While it restarts, its proxy answers. A wait has to come back.
	restarting := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer restarting.Close()
	away, err := NewClient(restarting.URL, "fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	away.transport = restarting.Client().Transport.(*http.Transport).Clone()
	defer away.CloseIdleConnections()
	for method, again := range map[string]bool{"GET": true, "POST": false} {
		req, err := http.NewRequestWithContext(t.Context(), method, "http://crq/api/agent/wait", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := away.RoundTrip(req); errors.Is(err, io.ErrUnexpectedEOF) != again || err == nil {
			t.Errorf("%s during a restart: %v", method, err)
		}
	}
	// The writer's own refusal comes through as such.
	if code, got := ask("GET", "/api/private", ""); code != http.StatusForbidden || !strings.Contains(got, "not from here") {
		t.Fatalf("%d %s", code, got)
	}
}
