package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

type reportGateway interface {
	ApplyReportOnce(context.Context, gh.ReportOperation) (gh.ReportReceipt, error)
}

// This endpoint only accepts the typed wire format sent by ApplyReportOnce.
// Never relay an arbitrary GitHub URL, GraphQL operation or mutation body.
func (s *Server) handleReportOnce(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-CRQ-Report-Once", "1")
	refuse := func(err *gh.CommentRefusal) {
		w.Header().Set("X-CRQ-Report-Outcome", "refused")
		writeJSON(w, err.Status, err)
	}
	gateway, ok := s.opts.Gateway.(reportGateway)
	if !ok || s.opts.ReadOnly || strings.TrimSpace(s.opts.GatewayToken) == "" ||
		r.Header.Values("Origin") != nil || r.Header.Values("Referer") != nil ||
		r.Header.Values("Sec-Fetch-Site") != nil || r.Header.Values("Sec-Fetch-Mode") != nil {
		refuse(&gh.CommentRefusal{Status: http.StatusForbidden, Local: true})
		return
	}
	if status, _ := s.gatewayDenial(r); status != 0 {
		refuse(&gh.CommentRefusal{Status: status, Local: true})
		return
	}
	invalid := &gh.CommentRefusal{Status: http.StatusBadRequest, Local: true}
	if r.URL.EscapedPath() != "/api/gateway/report" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		refuse(invalid)
		return
	}
	if r.Method == http.MethodGet && r.ContentLength == 0 && len(r.TransferEncoding) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if r.Method != http.MethodPost || media != "application/json" {
		refuse(invalid)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	var op gh.ReportOperation
	if err != nil || json.Unmarshal(raw, &op) != nil || !op.Valid() {
		refuse(invalid)
		return
	}
	// Matching the canonical encoding rejects duplicate, case-aliased
	// and unknown fields, including conflicting identifiers.
	canonical, err := json.Marshal(op)
	if err != nil || !bytes.Equal(raw, canonical) {
		refuse(invalid)
		return
	}
	// The body is complete. The ordinary server read deadline must not
	// cancel a validated write while awaiting GitHub's response.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	receipt, err := gateway.ApplyReportOnce(withCaller(r), op)
	if rejection, ok := err.(*gh.CommentRefusal); ok && rejection.Valid() && receipt == (gh.ReportReceipt{}) {
		refuse(rejection)
		return
	}
	if err != nil || !receipt.Matches(op) {
		http.Error(w, "report effect unconfirmed", http.StatusBadGateway)
		return
	}
	w.Header().Set("X-CRQ-Report-Outcome", "confirmed")
	writeJSON(w, http.StatusOK, receipt)
}
