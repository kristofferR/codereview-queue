package serve

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const relayBody = `{"repo":"o/r","pr":7,"head":"abc","host":"mac","dismiss":["one","two"],"reason":"expected"}`

func relayRequest(method, suffix, body string) *http.Request {
	r := httptest.NewRequest(method, "http://localhost/api/gateway/agent"+suffix, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer test")
	r.Header.Set("X-CRQ-Client", "1")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Cookie", "private")
	return r
}

func TestV3AgentWaitWhenWriterRestarts(t *testing.T) {
	dir := t.TempDir()
	h := (&Server{opts: Options{GatewayToken: "test", V3AgentDir: func(string) (string, error) { return dir, nil }}}).routes()
	for _, tc := range []struct {
		req    *http.Request
		status int
		marker string
	}{
		{relayRequest("GET", "/wait?repo=o/r&pr=7", ""), 503, "restarting"},
		{relayRequest("GET", "?repo=o/r&pr=7", ""), 502, ""},
		{relayRequest("POST", "", relayBody), 502, ""},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, tc.req)
		if w.Code != tc.status || w.Header().Get("X-CRQ-Agent") != tc.marker {
			t.Fatalf("unexpected restart response %d %v", w.Code, w.Header())
		}
	}
}

func TestV3AgentDenials(t *testing.T) {
	opts := Options{GatewayToken: "test", V3AgentDir: func(repo string) (string, error) {
		t.Fatalf("invalid request reached route lookup for %q", repo)
		return "", nil
	}}
	const get = "?repo=o/r&pr=7"
	reject := func(o Options, r *http.Request) {
		t.Helper()
		w := httptest.NewRecorder()
		(&Server{opts: o}).routes().ServeHTTP(w, r)
		if w.Code < 400 || w.Header().Get("X-CRQ-Agent") != "" {
			t.Errorf("accepted %s %s: %d", r.Method, r.RequestURI, w.Code)
		}
	}
	for _, field := range []string{"Authorization", "X-CRQ-Client"} {
		r := relayRequest("GET", get, "")
		r.Header.Del(field)
		reject(opts, r)
	}
	for _, field := range []string{"Origin", "Sec-Fetch-Site", "Referer"} {
		r := relayRequest("POST", "", relayBody)
		r.Header.Set(field, "http://localhost")
		reject(opts, r)
	}
	disabled := opts
	disabled.GatewayToken = ""
	r := relayRequest("GET", get, "")
	r.RemoteAddr = "127.0.0.1:1234"
	reject(disabled, r)
	readonly := opts
	readonly.ReadOnly = true
	for _, path := range []string{"", "/verify"} {
		reject(readonly, relayRequest("POST", path, relayBody))
	}
	for _, path := range []string{"/work", "/wait", "/api/agent", "/verify?repo=other/repo", get} {
		reject(opts, relayRequest("POST", path, relayBody))
	}
	for _, qs := range []string{"/verify", "/%77ait" + get, "?repo=O/R&pr=7", "?repo=o/..&pr=7", "?pr=7",
		"/inspect" + get + "&resume=true", "/inspect" + get + "&receipt=1", get + "&inspect=0", "/wait" + get + "&inspect=1",
		get + "&pr=8", get + "&branch=main", get + "&repo=o/r", get + "&Repo=other/repo", get + "&url=http://elsewhere"} {
		reject(opts, relayRequest("GET", qs, ""))
	}
	reject(opts, relayRequest("HEAD", get, ""))
	reject(opts, relayRequest("GET", get, relayBody))
	for _, body := range []string{`{"repo":"o/r","Repo":"other/repo"}`, `{"repo":"other/repo","rep\u006f":"o/r"}`,
		`{"repo":"o/r","pr":7,"pr":8}`, `{"repo":"O/R"}`, `{"target":{"repo":"o/r"}}`,
		`{"repo":"o/r","dismiss":["one",{"repo":"other/repo"}]}`, `{"repo":"o/r","dismiss":[]}`,
		`{"repo":"o/r","dismiss":["one",null]}`, `{"repo":"o/r","dismiss":["one"],"dismiss":["two"]}`,
		relayBody + relayBody, relayBody + strings.Repeat(" ", maxAgentIntent)} {
		reject(opts, relayRequest("POST", "", body))
	}
}

func relayWithWriter(t *testing.T, handle http.HandlerFunc) http.Handler {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(dir, "control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	writer := &http.Server{Handler: handle}
	go writer.Serve(listener)
	t.Cleanup(func() { writer.Close() })
	return (&Server{opts: Options{GatewayToken: "test", V3AgentDir: func(repo string) (string, error) {
		if repo != "o/r" {
			return "", errors.New("private route details")
		}
		return dir, nil
	}}}).routes()
}

func TestV3AgentRelayRenewal(t *testing.T) {
	const intent = `{"repo":"o/r","pr":7,"receipt":123,"host":"mac","renew":true}`
	handler := relayWithWriter(t, func(w http.ResponseWriter, r *http.Request) {
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != intent {
			t.Errorf("lost renewal intent: %s (%v)", body, err)
		}
		io.WriteString(w, `{"writer":true}`)
	})
	for _, path := range []string{"/verify", ""} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, relayRequest("POST", path, intent))
		if w.Code != 200 || w.Header().Get("X-CRQ-Agent") != "1" {
			t.Fatalf("renewal relay %s: %d", path, w.Code)
		}
	}
}

func TestV3AgentRelay(t *testing.T) {
	var calls atomic.Int32
	handler := relayWithWriter(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Host != "crq" || r.Header.Get("Authorization")+r.Header.Get("Cookie")+r.Header.Get("X-CRQ-Client") != "" {
			t.Error("forwarded gateway headers")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method == "POST" && string(body) != relayBody {
			t.Errorf("writer body: %q (%v)", body, err)
		}
		w.Header().Set("Set-Cookie", "private")
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /api/agent?repo=o/r&branch=main", "GET /api/agent/wait?repo=o/r&pr=7&after=1", "GET /api/agent/inspect?pr=7&repo=o%2Fr":
		case "POST /api/agent/verify":
			w.WriteHeader(http.StatusBadRequest)
		case "POST /api/agent":
			w.Header().Set("Location", "/api/work")
			w.WriteHeader(http.StatusTemporaryRedirect)
		default:
			t.Errorf("unexpected writer request %s %s", r.Method, r.URL)
		}
		io.WriteString(w, `{"writer":true}`)
	})
	for i, tc := range []struct {
		request *http.Request
		status  int
	}{
		{relayRequest("GET", "?repo=o/r&branch=main", ""), 200},
		{relayRequest("GET", "/inspect?pr=7&repo=o%2Fr", ""), 200},
		{relayRequest("GET", "/wait?repo=o/r&pr=7&after=1", ""), 200},
		{relayRequest("POST", "/verify", relayBody), 400},
		{relayRequest("POST", "", relayBody), 307},
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, tc.request)
		if w.Code != tc.status || w.Body.String() != `{"writer":true}` || w.Header().Get("X-CRQ-Agent") != "1" ||
			w.Header().Get("Location")+w.Header().Get("Set-Cookie") != "" || int(calls.Load()) != i+1 {
			t.Fatalf("relay response %d %s %v, calls=%d", w.Code, w.Body.String(), w.Header(), calls.Load())
		}
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, relayRequest("GET", "%2fwait?repo=o/r&pr=7", ""))
	if w.Header().Get("X-CRQ-Agent") != "" || calls.Load() != 5 {
		t.Fatal("encoded path reached the writer")
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, relayRequest("GET", "?repo=o/private&pr=1", ""))
	if w.Code != 403 || w.Header().Get("X-CRQ-Agent") != "" || strings.Contains(w.Body.String(), "private route details") {
		t.Errorf("unmapped repo: %d %s", w.Code, w.Body)
	}
}

func TestV3InspectionLegacyWriter(t *testing.T) {
	legacy := http.NewServeMux()
	legacy.HandleFunc("GET /api/agent", func(w http.ResponseWriter, r *http.Request) {
		t.Error("inspection requested the full agent response")
		io.WriteString(w, "PRIVATE")
	})
	h := relayWithWriter(t, legacy.ServeHTTP)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, relayRequest("GET", "/inspect?repo=o/r&pr=7", ""))
	if w.Code != 404 || strings.Contains(w.Body.String(), "PRIVATE") {
		t.Fatalf("unexpected legacy response %d %s", w.Code, w.Body)
	}
}

func TestV3AgentWaitCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	started, stopped := make(chan struct{}), make(chan struct{})
	handler := relayWithWriter(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(stopped)
	})
	req, abort := context.WithCancel(ctx)
	defer abort()
	go handler.ServeHTTP(httptest.NewRecorder(), relayRequest("GET", "/wait?repo=o/r&pr=7", "").WithContext(req))
	select {
	case <-ctx.Done():
		t.Fatal("wait never reached writer")
	case <-started:
		abort()
	}
	select {
	case <-ctx.Done():
		t.Fatal("writer did not receive cancellation")
	case <-stopped:
	}
}

func TestV3AgentUncertainWrite(t *testing.T) {
	var calls atomic.Int32
	handler := relayWithWriter(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			panic(http.ErrAbortHandler)
		case 2:
			w.Header().Set("Content-Length", "20")
		default:
			w.Header().Set("Content-Length", "16777217")
		}
		io.WriteString(w, "partial")
	})
	for i := int32(1); i <= 3; i++ {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, relayRequest("POST", "", relayBody))
		if calls.Load() != i || w.Code != 502 || w.Header().Get("X-CRQ-Agent") != "" || strings.Contains(w.Body.String(), "partial") {
			t.Fatalf("unconfirmed write %d: calls=%d, response=%d %q", i, calls.Load(), w.Code, w.Body)
		}
	}
}
