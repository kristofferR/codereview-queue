package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

type tidyGateway interface {
	DeleteRequestOnce(context.Context, gh.CommentDeletion) error
}

// handleDeleteRequest removes one review request the writer posted itself. It
// belongs to the single-attempt comment route and uses the same headers.
func (s *Server) handleDeleteRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-CRQ-Comment-Once", "1")
	refuse := func(refusal *gh.CommentRefusal) {
		w.Header().Set("X-CRQ-Comment-Outcome", "refused")
		writeJSON(w, refusal.Status, refusal)
	}
	if status, _ := s.gatewayDenial(r); status != 0 {
		refuse(&gh.CommentRefusal{Status: status, Local: true})
		return
	}
	gateway, ok := s.opts.GitHub.(tidyGateway)
	if !ok || s.opts.ReadOnly {
		refuse(&gh.CommentRefusal{Status: http.StatusForbidden, Local: true})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	var d gh.CommentDeletion
	if err == nil {
		err = json.Unmarshal(raw, &d)
	}
	// Only the canonical encoding rules out duplicate and unknown fields.
	if canonical, e := json.Marshal(d); err != nil || e != nil || !bytes.Equal(raw, canonical) || !d.Valid() {
		refuse(&gh.CommentRefusal{Status: http.StatusBadRequest, Local: true})
		return
	}
	err = gateway.DeleteRequestOnce(withCaller(r), d)
	if refusal, ok := err.(*gh.CommentRefusal); ok && refusal.Valid() {
		refuse(refusal)
		return
	}
	if err != nil {
		http.Error(w, "could not confirm the deletion", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
