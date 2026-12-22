package gateway

import (
	"net/http"
	"strings"
)

// maxIntent bounds what a client may send to the writer.
const maxIntent = 64 << 10

// handleWriter hands a request to the review writer in this process. This
// decides who may ask, and the writer decides what.
func (s *Server) handleWriter(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if strings.TrimSpace(s.opts.Token) == "" || s.opts.Writer == nil {
		http.Error(w, "this server answers no other machine for its writer", http.StatusForbidden)
		return
	}
	if !s.Authorize(w, r) {
		return
	}
	if r.Method != http.MethodGet && fromPage(r) {
		http.Error(w, "writes unavailable", http.StatusForbidden)
		return
	}
	w.Header().Set("X-CRQ-Writer", "1")
	in := r.Clone(r.Context())
	in.URL.Path, in.URL.RawPath = "/api/"+r.PathValue("path"), ""
	in.Body = http.MaxBytesReader(w, r.Body, maxIntent)
	s.opts.Writer.ServeHTTP(w, in)
}

// fromPage reports a request that a browser sent for some web page. No crq
// client looks like that.
func fromPage(r *http.Request) bool {
	for _, name := range []string{"Origin", "Sec-Fetch-Site", "Sec-Fetch-Mode", "Referer"} {
		if r.Header.Values(name) != nil {
			return true
		}
	}
	return false
}
