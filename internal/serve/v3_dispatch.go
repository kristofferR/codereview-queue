package serve

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

// Comment forwarding is deliberately separate from the retrying proxy.
// The GET probe also works when the dashboard has no v2 queue snapshot.
type commentGateway interface {
	PostIssueCommentOnce(context.Context, string, int, string) (GitHubResponse, error)
}

func (s *Server) handleCommentOnce(w http.ResponseWriter, r *http.Request) {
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
	gateway, ok := s.opts.Gateway.(commentGateway)
	if !ok || s.opts.ReadOnly {
		refuse(&gh.CommentRefusal{Status: http.StatusForbidden, Local: true})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var in struct {
		Repo string `json:"repo"`
		PR   int    `json:"pr"`
		Body string `json:"body"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF || in.Repo == "" || in.PR < 1 || in.Body == "" {
		refuse(&gh.CommentRefusal{Status: http.StatusBadRequest, Local: true})
		return
	}
	reply, err := gateway.PostIssueCommentOnce(withCaller(r), in.Repo, in.PR, in.Body)
	if rejection, ok := err.(*gh.CommentRefusal); ok && rejection.Valid() && reply.Status == 0 && len(reply.Body) == 0 {
		refuse(rejection)
		return
	}
	if err != nil || reply.Status != http.StatusCreated {
		// Keep gateway, credential and private GitHub diagnostics local.
		http.Error(w, "could not confirm comment creation", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(reply.Body)
}
