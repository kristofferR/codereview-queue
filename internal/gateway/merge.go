package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

type mergeGateway interface {
	MergeOnce(context.Context, gh.MergeOperation) (gh.MergeReceipt, error)
}

// handleMergeOnce accepts only the typed merge of one exact commit. It answers
// with an outcome header only when it knows what happened. Anything else
// leaves the caller to read the pull request.
func (s *Server) handleMergeOnce(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-CRQ-Merge-Once", "1")
	refuse := func(refusal *gh.MergeRefusal) {
		w.Header().Set("X-CRQ-Merge-Outcome", "refused")
		writeJSON(w, http.StatusConflict, refusal)
	}
	gateway, ok := s.opts.GitHub.(mergeGateway)
	if !ok || s.opts.ReadOnly || strings.TrimSpace(s.opts.Token) == "" ||
		r.Header.Values("Origin") != nil || r.Header.Values("Referer") != nil ||
		r.Header.Values("Sec-Fetch-Site") != nil || r.Header.Values("Sec-Fetch-Mode") != nil {
		refuse(&gh.MergeRefusal{Reason: "the gateway does not accept merges"})
		return
	}
	if status, _ := s.gatewayDenial(r); status != 0 {
		refuse(&gh.MergeRefusal{Reason: "the gateway did not authenticate the writer"})
		return
	}
	if r.Method == http.MethodGet {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
	var op gh.MergeOperation
	if err != nil || json.Unmarshal(raw, &op) != nil || !op.Valid() {
		refuse(&gh.MergeRefusal{Reason: "invalid merge request"})
		return
	}
	// Only the canonical encoding rules out duplicate and unknown fields.
	if canonical, err := json.Marshal(op); err != nil || !bytes.Equal(raw, canonical) {
		refuse(&gh.MergeRefusal{Reason: "invalid merge request"})
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	receipt, err := gateway.MergeOnce(withCaller(r), op)
	var refusal *gh.MergeRefusal
	switch {
	case errors.As(err, &refusal):
		refuse(refusal)
	case err != nil:
		http.Error(w, "merge unconfirmed", http.StatusBadGateway)
	default:
		w.Header().Set("X-CRQ-Merge-Outcome", "accepted")
		writeJSON(w, http.StatusOK, receipt)
	}
}
