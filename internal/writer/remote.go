package writer

import (
	"context"
	"net/http"
)

// remoteRoutes are open to an authenticated client on another machine: the
// agent protocol, the queue, its holds and its settings. Raw events,
// handoffs, fix receipts, report writes and journal repair are not.
var remoteRoutes = []string{
	"GET /api/agent", "GET /api/agent/inspect", "GET /api/agent/wait", "POST /api/agent/verify", "POST /api/agent",
	"GET /api/overview", "GET /api/why", "GET /api/wait", "GET /api/summary", "GET /api/suggestions", "POST /api/refresh",
	"POST /api/hold", "POST /api/prioritize", "POST /api/cancel",
	"GET /api/repos", "PUT /api/repos", "GET /api/filters", "PUT /api/filters",
	"GET /api/reviewers", "PUT /api/reviewers", "POST /api/reviewers", "DELETE /api/reviewers", "PUT /api/accounts",
	"GET /api/policy", "PUT /api/rule", "DELETE /api/rule", "POST /api/rule/preview",
}

// Remote serves what a client on another machine may use, until ctx ends. The
// caller has to authenticate it first.
func (w *Writer) Remote(ctx context.Context) http.Handler {
	mux, local := http.NewServeMux(), w.c.local()
	for _, route := range remoteRoutes {
		mux.Handle(route, local)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "run this command on the machine crq serve runs on", http.StatusForbidden)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		own, stop := context.WithCancel(r.Context())
		defer stop()
		defer context.AfterFunc(ctx, stop)()
		mux.ServeHTTP(w, r.WithContext(own))
	})
}
