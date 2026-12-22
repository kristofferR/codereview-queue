package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

type reactionGateway interface {
	ReactOnce(ctx context.Context, repo string, commentID int64, content string) error
}

// handleReactionOnce answers the same way as the single-attempt comment route.
func (s *Server) handleReactionOnce(w http.ResponseWriter, r *http.Request) {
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
	gateway, ok := s.opts.GitHub.(reactionGateway)
	if !ok || s.opts.ReadOnly {
		refuse(&gh.CommentRefusal{Status: http.StatusForbidden, Local: true})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var in struct {
		Repo      string `json:"repo"`
		CommentID int64  `json:"comment_id"`
		Content   string `json:"content"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		refuse(&gh.CommentRefusal{Status: http.StatusBadRequest, Local: true})
		return
	}
	err := gateway.ReactOnce(withCaller(r), in.Repo, in.CommentID, in.Content)
	if rejection, ok := err.(*gh.CommentRefusal); ok && rejection.Valid() {
		refuse(rejection)
		return
	}
	if err != nil {
		http.Error(w, "could not confirm the reaction", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusCreated)
}
