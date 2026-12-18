package crq

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAgentGatewayIsScopedAndFailsClosed(t *testing.T) {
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
	t.Setenv("CRQ_SERVER_URL", srv.URL)
	t.Setenv("CRQ_SERVER_TOKEN", "")
	if _, err := NewAgentGateway(); err == nil {
		t.Fatal("unauthenticated gateway accepted")
	}
	t.Setenv("CRQ_SERVER_TOKEN", "fixture")
	t.Setenv("CRQ_SERVER_URL", "http://127.0.0.1:7777")
	if _, err := NewAgentGateway(); err == nil {
		t.Fatal("HTTP agent route accepted")
	}
	t.Setenv("CRQ_SERVER_URL", srv.URL)
	g, err := NewAgentGateway()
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

func TestGatewayConfigOverrides(t *testing.T) {
	for _, mode := range []string{"file", "explicit", "empty"} {
		t.Run(mode, func(t *testing.T) {
			wantToken := ""
			if mode == "file" {
				wantToken = "file-token"
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wantAuth := ""
				if wantToken != "" {
					wantAuth = "Bearer " + wantToken
				}
				if r.Header.Get("Authorization") != wantAuth {
					t.Errorf("unexpected gateway authorization %q", r.Header.Get("Authorization"))
				}
				fmt.Fprint(w, `{"number":7,"state":"open","head":{"sha":"abc"}}`)
			}))
			defer srv.Close()
			fileURL := srv.URL
			if mode == "empty" {
				// Falling back to this file instead of loopback must fail.
				fileURL = "invalid-url"
			}
			path := filepath.Join(t.TempDir(), "config")
			if err := os.WriteFile(path, []byte("CRQ_SERVER_URL="+fileURL+"\nCRQ_SERVER_TOKEN=file-token\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CRQ_CONFIG", path)
			t.Setenv("CRQ_SERVER_TOKEN", "")
			if err := os.Unsetenv("CRQ_SERVER_TOKEN"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CRQ_SERVER_URL", "")
			switch mode {
			case "file":
				if err := os.Unsetenv("CRQ_SERVER_URL"); err != nil {
					t.Fatal(err)
				}
			case "explicit":
				t.Setenv("CRQ_SERVER_URL", srv.URL)
			}
			client, err := NewGatewayClient()
			if err != nil {
				t.Fatal(err)
			}
			if mode != "empty" {
				if _, err := client.GetPull(t.Context(), "o/r", 7); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
