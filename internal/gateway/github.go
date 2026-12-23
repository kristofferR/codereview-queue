package gateway

import (
	"context"
	"crypto/subtle"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const maxGatewayRequestBody = 256 << 20

// GitHub is the direct, persistent GitHub transport supplied by the crq
// process. Keeping this as an interface avoids teaching the dashboard package
// anything about GitHub's API client.
type GitHub interface {
	Forward(ctx context.Context, method, requestURI string, body []byte) (Response, error)
}

type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// handleGitHub is the control-plane boundary: every short-lived crq process
// sends its GitHub HTTP request here, and only this long-lived process reaches
// api.github.com. That gives the whole fleet one ETag cache and one backoff
// owner without moving command semantics or local-work inspection to a remote
// machine.
func (s *Server) handleGitHub(w http.ResponseWriter, r *http.Request) {
	// Stamped on every answer this handler gives, forwarded or its own, so a
	// client can tell a reply from crq serve apart from one invented in front of
	// it. Under the documented reverse-proxy topology a dead backend still
	// answers — the proxy returns 502/503 — and without this the client cannot
	// distinguish "GitHub returned 502 and serve relayed it" from "serve is
	// gone". The counterpart to the X-CRQ-Client header clients send.
	w.Header().Set("X-CRQ-Gateway", "1")
	if s.opts.GitHub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the GitHub gateway is not configured"})
		return
	}
	if !s.Authorize(w, r) {
		return
	}
	// A command of 2.x moves its own queue when nobody else does. One that was
	// left waiting would ask for the reviews that this queue has asked for.
	if strings.HasPrefix(r.UserAgent(), "crq/2.") {
		writeJSON(w, http.StatusUpgradeRequired, map[string]string{"error": "this server runs crq 3. Update crq on this machine, then run the command again"})
		return
	}

	// The server's ordinary 60-second ReadTimeout protects small endpoints. A
	// declared large gateway body gets a proportional authenticated extension,
	// still bounded, so the supported state size does not become a slow-client
	// denial-of-service path.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(gatewayBodyReadTimeout(r.ContentLength)))
	// GitHub accepts 100 MiB git blobs. A UTF-8 blob request JSON-escapes the
	// state content, so leave enough bounded room for the largest supported blob.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxGatewayRequestBody))
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "GitHub request body is too large"})
		return
	}
	// The deadline was for reading the request, and it has been read. Left in
	// place it expires under a forward that is still running, and net/http
	// treats that as the client going away: the request context is cancelled and
	// the caller gets a 502 "context canceled" for a request GitHub was about to
	// answer. A client that really disconnects still cancels it.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	requestURI, ok := githubRequestURI(r)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid GitHub gateway path"})
		return
	}
	result, err := s.opts.GitHub.Forward(withCaller(r), r.Method, requestURI, body)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	for key, values := range result.Header {
		if hopByHopHeader(key) {
			continue
		}
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	status := result.Status
	if status == 0 {
		status = http.StatusBadGateway
	}
	w.WriteHeader(status)
	_, _ = w.Write(result.Body)
}

// gatewayReadFloor is the shortest window a gateway request body gets.
var gatewayReadFloor = 60 * time.Second

func gatewayBodyReadTimeout(contentLength int64) time.Duration {
	minimum := gatewayReadFloor
	const (
		maximum = 45 * time.Minute
		// 128 KiB/s lets the full gateway body arrive in about 35 minutes while
		// still expiring a stalled authenticated upload.
		minimumBytesPerSecond = 128 << 10
	)
	if contentLength <= 0 {
		return minimum
	}
	seconds := (contentLength + minimumBytesPerSecond - 1) / minimumBytesPerSecond
	timeout := time.Duration(seconds) * time.Second
	if timeout < minimum {
		return minimum
	}
	if timeout > maximum {
		return maximum
	}
	return timeout
}

func githubRequestURI(r *http.Request) (string, bool) {
	requestURI, ok := strings.CutPrefix(r.URL.EscapedPath(), "/api/github")
	if !ok || !strings.HasPrefix(requestURI, "/") {
		return "", false
	}
	if r.URL.RawQuery != "" {
		requestURI += "?" + r.URL.RawQuery
	}
	return requestURI, true
}

func (s *Server) handleGatewayHealth(w http.ResponseWriter, r *http.Request) {
	if s.opts.GitHub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "the GitHub gateway is not configured"})
		return
	}
	if !s.Authorize(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) Authorize(w http.ResponseWriter, r *http.Request) bool {
	if status, reason := s.gatewayDenial(r); status != 0 {
		writeJSON(w, status, map[string]string{"error": reason})
		return false
	}
	return true
}

func (s *Server) gatewayDenial(r *http.Request) (int, string) {
	if r.Header.Get("X-CRQ-Client") != "1" {
		return http.StatusForbidden, "missing crq client header"
	}
	if err := s.AddressedHere(r); err != nil {
		return http.StatusForbidden, err.Error()
	}
	if !s.gatewayAuthorized(r) {
		return http.StatusUnauthorized, "the GitHub gateway requires CRQ_SERVER_TOKEN for non-loopback clients"
	}
	return 0, ""
}

func (s *Server) gatewayAuthorized(r *http.Request) bool {
	want := strings.TrimSpace(s.opts.Token)
	if want == "" {
		return remoteIsLoopback(r.RemoteAddr) && hostIsLoopback(r.Host)
	}
	scheme, got, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	got = strings.TrimSpace(got)
	return len(got) == len(want) && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func hostIsLoopback(raw string) bool {
	host, _, err := net.SplitHostPort(raw)
	if err != nil {
		host = raw
	}
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func remoteIsLoopback(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func hopByHopHeader(key string) bool {
	switch http.CanonicalHeaderKey(key) {
	case "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Content-Length":
		return true
	}
	return false
}
