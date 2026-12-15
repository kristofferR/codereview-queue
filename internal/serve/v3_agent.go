package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

const maxAgentIntent = 64 << 10

// Only the interactive agent protocol crosses the gateway. The dashboard
// and other control socket operations have different trust boundaries.
func (s *Server) handleV3Agent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/api/gateway")
	switch r.Method + " " + path {
	case "GET /agent", "GET /agent/inspect", "GET /agent/wait", "POST /agent", "POST /agent/verify":
	default:
		http.NotFound(w, r)
		return
	}
	if strings.TrimSpace(s.opts.GatewayToken) == "" || s.opts.V3AgentDir == nil {
		http.Error(w, "agent relay disabled", http.StatusForbidden)
		return
	}
	if !s.authorizeGateway(w, r) {
		return
	}

	var repo string
	var body []byte
	if r.Method == http.MethodPost {
		if s.opts.ReadOnly || r.Header.Values("Origin") != nil || r.Header.Values("Sec-Fetch-Site") != nil ||
			r.Header.Values("Sec-Fetch-Mode") != nil || r.Header.Values("Referer") != nil {
			http.Error(w, "agent writes unavailable", http.StatusForbidden)
			return
		}
		media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if media != "application/json" || r.URL.RawQuery != "" || r.URL.ForceQuery {
			http.Error(w, "expected an agent JSON body without a query", http.StatusBadRequest)
			return
		}
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxAgentIntent))
		if err != nil {
			http.Error(w, "cannot read agent intent", http.StatusRequestEntityTooLarge)
			return
		}
		repo = agentIntentRepo(body)
	} else if r.ContentLength == 0 && len(r.TransferEncoding) == 0 {
		repo = agentQueryRepo(path, r.URL.RawQuery)
	}
	if !v3.ValidRepo(repo) {
		http.Error(w, "invalid agent target", http.StatusBadRequest)
		return
	}
	dir, err := s.opts.V3AgentDir(repo)
	if err != nil || !filepath.IsAbs(dir) {
		http.Error(w, "agent route unavailable", http.StatusForbidden)
		return
	}
	unavailable := func() {
		// Only an authenticated wait on a still-shared route may reattach.
		// Never retry a write after a lost response.
		if r.Method == http.MethodGet && path == "/agent/wait" {
			w.Header().Set("X-CRQ-Agent", "restarting")
			http.Error(w, "agent writer restarting", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "agent writer unavailable", http.StatusBadGateway)
	}
	socket := filepath.Join(dir, "control.sock")
	if info, err := os.Lstat(socket); errors.Is(err, os.ErrNotExist) {
		unavailable()
		return
	} else if err != nil || info.Mode()&os.ModeSocket == 0 {
		http.Error(w, "agent writer unavailable", http.StatusBadGateway)
		return
	}

	// A fresh, single-use transport cannot replay POSTs, follow redirects,
	// forward bearer credentials or use an environment proxy.
	ctx, cancel := context.WithTimeout(r.Context(), v3.WorkLease)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, "http://crq/api"+path, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "invalid agent request", http.StatusBadRequest)
		return
	}
	req.URL.RawQuery = r.URL.RawQuery
	req.Header.Set("Content-Type", "application/json")
	tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 16 << 10,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socket)
		}}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		unavailable()
		return
	}
	defer resp.Body.Close()
	if resp.ContentLength > v3.MaxRecordSize {
		http.Error(w, "agent writer response too large", http.StatusBadGateway)
		return
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, v3.MaxRecordSize+1))
	if err != nil {
		unavailable()
		return
	}
	if len(data) > v3.MaxRecordSize {
		http.Error(w, "invalid agent writer response", http.StatusBadGateway)
		return
	}
	w.Header().Set("X-CRQ-Agent", "1")
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

func agentQueryRepo(path, raw string) string {
	q, err := url.ParseQuery(raw)
	if err != nil || q.Has("pr") == q.Has("branch") {
		return ""
	}
	if path == "/agent/inspect" && len(q) != 2 {
		return "" // Inspection cannot also identify or resume an owner.
	}
	for key, values := range q {
		if len(values) != 1 {
			return ""
		}
		switch key {
		case "repo", "pr", "branch", "host", "receipt", "resume", "after", "until":
		default:
			return ""
		}
	}
	return q.Get("repo")
}

// The writer uses encoding/json's case-insensitive field matching. Reject
// aliases and duplicate keys before routing, including escaped spellings.
func agentIntentRepo(body []byte) string {
	d := json.NewDecoder(bytes.NewReader(body))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return ""
	}
	seen := make(map[string]bool)
	var repo string
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] {
			return ""
		}
		seen[name] = true
		if name == "dismiss" {
			var ids []string
			if err := d.Decode(&ids); err != nil || len(ids) == 0 {
				return ""
			}
			for _, id := range ids {
				if strings.TrimSpace(id) == "" {
					return ""
				}
			}
			continue
		}
		value, err := d.Token()
		if _, nested := value.(json.Delim); err != nil || nested {
			return ""
		}
		switch name {
		case "repo":
			repo, _ = value.(string)
		case "pr", "head", "branch", "base_branch", "base_head", "stack", "policy_revision", "host",
			"receipt", "local_head", "dirty", "release", "renew", "verified", "valid_until", "proof", "reason":
		default:
			return ""
		}
	}
	if _, err := d.Token(); err != nil || d.Decode(new(json.RawMessage)) != io.EOF {
		return ""
	}
	return repo
}
