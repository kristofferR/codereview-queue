package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientNeedsHTTPSAndAToken(t *testing.T) {
	for endpoint, token := range map[string]string{"https://crq.example": "", "http://127.0.0.1:7777": "x", "https://me@crq.example": "x", "https://crq.example?a=b": "x"} {
		if _, err := NewClient(endpoint, token); err == nil {
			t.Errorf("accepted %s with token %q", endpoint, token)
		}
	}
}

// The token goes to the configured server and nowhere else, and nothing the
// caller set goes with it.
func TestClientFollowsNothing(t *testing.T) {
	calls := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("Cookie") != "" || !strings.HasPrefix(r.URL.Path, "/api/gateway/writer/") {
			t.Errorf("sent %s with %v", r.URL, r.Header)
		}
		if r.URL.Path == "/api/gateway/writer/moved" {
			w.Header().Set("X-CRQ-Writer", "1")
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		}
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	c.transport = srv.Client().Transport.(*http.Transport).Clone()
	defer c.CloseIdleConnections()
	for _, path := range []string{"/api/moved", "/api/unmarked"} { // some other server
		req, err := http.NewRequestWithContext(t.Context(), "POST", "http://crq"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Cookie", "never-forward")
		if resp, err := c.RoundTrip(req); err == nil {
			t.Errorf("%s: accepted HTTP %d", path, resp.StatusCode)
		}
		if req.Header.Get("Authorization") != "" {
			t.Error("the token leaked into the caller's request")
		}
	}
	if calls != 2 {
		t.Fatalf("%d requests", calls)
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
	c, err := NewClient(srv.URL, "fixture")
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
	away, err := NewClient(restarting.URL, "fixture")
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
