// Package gateway is the one path from crq to GitHub. A single long-lived
// process owns the credential, the response cache and the rate-limit backoff.
// Other crq processes send their requests here, and remote ones authenticate
// with the shared token. It knows nothing about the review queue.
package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"time"
)

type Options struct {
	// Addr, Host and AllowedHosts are the names this server answers to.
	// AllowedHosts are extra ones, such as a reverse proxy or a DNS alias:
	// the check exists to stop a name an attacker controls from being
	// rebound at this port, and crq cannot tell that from an alias somebody
	// set up on purpose.
	Addr         string
	Host         string
	AllowedHosts []string
	// Token authenticates clients that are not on loopback. Empty is safe
	// only for a loopback listener, which Authorize enforces.
	Token    string
	ReadOnly bool
	GitHub   GitHub
	// Requests reports what was asked of GitHub over the last window (zero
	// means all it has). Nil serves no accounting.
	Requests func(window time.Duration) any
	// GateRepo is the repository a write health check must be able to push to.
	GateRepo string
	// Health reports the revision being served and why it is not current. Nil
	// means nothing here can go stale, so a gateway that answers is healthy.
	Health func() (rev int64, err error)
	// AgentDir resolves an explicitly shared repository to a private local
	// writer. It is asked on every request, so access can be withdrawn at once.
	AgentDir func(repo string) (string, error)
	// Writer is the review writer in this process, as another machine may use
	// it. Nil when there is none.
	Writer http.Handler
}

type Server struct{ opts Options }

func New(opts Options) *Server { return &Server{opts} }

// Handler serves only the gateway. A dashboard on the same listener uses
// Register instead.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.Register(mux)
	return mux
}

func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/gateway/health", s.handleGatewayHealth)
	mux.HandleFunc("GET /api/gateway/comment", s.handleCommentOnce)
	mux.HandleFunc("POST /api/gateway/comment", s.handleCommentOnce)
	mux.HandleFunc("DELETE /api/gateway/comment", s.handleDeleteRequest)
	mux.HandleFunc("GET /api/gateway/reaction", s.handleReactionOnce)
	mux.HandleFunc("POST /api/gateway/reaction", s.handleReactionOnce)
	mux.HandleFunc("GET /api/gateway/report", s.handleReportOnce)
	mux.HandleFunc("POST /api/gateway/report", s.handleReportOnce)
	mux.HandleFunc("GET /api/gateway/merge", s.handleMergeOnce)
	mux.HandleFunc("POST /api/gateway/merge", s.handleMergeOnce)
	mux.HandleFunc("/api/gateway/agent", s.handleV3Agent)
	mux.HandleFunc("/api/gateway/agent/", s.handleV3Agent)
	mux.HandleFunc("/api/gateway/writer/{path...}", s.handleWriter)
	mux.HandleFunc("GET /api/requests", s.handleRequests)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete} {
		mux.HandleFunc(method+" /api/github/{path...}", s.handleGitHub)
	}
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	var payload bytes.Buffer
	enc := json.NewEncoder(&payload)
	enc.SetIndent("", "  ")
	if err := enc.Encode(body); err != nil {
		http.Error(w, "could not encode response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(payload.Bytes())
}
