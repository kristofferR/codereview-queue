package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kristofferR/codereview-queue/internal/gh/summary"
)

// ReportOperation binds one approved effect to the witnessed PR head. The
// gateway constructs every upstream request, including the GraphQL mutation.
type ReportOperation struct {
	Action       string `json:"action"`
	Repo         string `json:"repo"`
	PR           int    `json:"pr"`
	Head         string `json:"head"`
	Actor        string `json:"actor"`
	SummaryID    int64  `json:"summary_id,omitempty"`
	SummaryBody  string `json:"summary_body,omitempty"`
	PreviousBody string `json:"previous_body,omitempty"`
	CommentID    int64  `json:"comment_id,omitempty"`
	BotLogin     string `json:"bot_login,omitempty"`
	BotBody      string `json:"bot_body,omitempty"`
	CheckID      string `json:"check_id,omitempty"`
	CheckName    string `json:"check_name,omitempty"`
	JobID        int64  `json:"job_id,omitempty"`
	RunID        int64  `json:"run_id,omitempty"`
	Attempt      int    `json:"attempt,omitempty"`
}

type ReportReceipt struct {
	Action    string `json:"action"`
	Actor     string `json:"actor"`
	SummaryID int64  `json:"summary_id,omitempty"`
	CommentID int64  `json:"comment_id,omitempty"`
	CheckID   string `json:"check_id,omitempty"`
	JobID     int64  `json:"job_id,omitempty"`
	RunID     int64  `json:"run_id,omitempty"`
	Attempt   int    `json:"attempt,omitempty"`
}

var (
	reportHead           = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	reportLogin          = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,99}$`)
	reportNode           = regexp.MustCompile(`^[A-Za-z0-9_+/=-]{1,256}$`)
	ErrReportUnconfirmed = errors.New("report effect unconfirmed, reconcile before another write")
)

func validReportRepo(repo string) bool {
	return len(repo) <= 200 && commentRepo.MatchString(repo) && !strings.HasSuffix(repo, "/.") && !strings.HasSuffix(repo, "/..")
}

func validReportCheck(id, name string) bool {
	return reportNode.MatchString(id) && len(name) <= 1024 && strings.TrimSpace(name) != "" &&
		utf8.ValidString(name) && !strings.ContainsAny(name, "\r\n\x00")
}

func validCommentBody(body string) bool {
	return len(body) <= 65536 && utf8.ValidString(body) && strings.TrimSpace(body) != "" && !strings.ContainsRune(body, 0)
}

// Valid runs on both gateway hops, before anything reaches GitHub.
func (op ReportOperation) Valid() bool {
	if !validReportRepo(op.Repo) || op.PR <= 0 || !reportHead.MatchString(op.Head) || !reportLogin.MatchString(op.Actor) {
		return false
	}
	noBot := op.CommentID == 0 && op.BotLogin == "" && op.BotBody == ""
	if op.Action == "rerun" {
		return noBot && op.SummaryID == 0 && op.SummaryBody == "" && op.PreviousBody == "" &&
			validReportCheck(op.CheckID, op.CheckName) && op.JobID > 0 && op.RunID > 0 && op.Attempt > 0
	}
	if op.CheckID != "" || op.CheckName != "" || op.JobID != 0 || op.RunID != 0 || op.Attempt != 0 ||
		!validCommentBody(op.SummaryBody) || strings.Contains(op.SummaryBody, "@") {
		return false
	}
	key := fmt.Sprintf("%s#%d", op.Repo, op.PR)
	note, payload, ok := summary.Parse(key, op.SummaryBody)
	heading := fmt.Sprintf("## Review status · [`%s`](https://github.com/%s/commit/%s)\n", op.Head[:12], op.Repo, op.Head)
	// Model-written text needs its attribution, and nothing else has one.
	if !ok || !strings.HasPrefix(payload, heading) || strings.Contains(payload, summary.Described) == (note == "") {
		return false
	}
	switch op.Action {
	case "create":
		return noBot && op.SummaryID == 0 && op.PreviousBody == "" && summary.PreservesArchive("", payload)
	case "update":
		_, old, ok := summary.Parse(key, op.PreviousBody)
		return noBot && op.SummaryID > 0 && validCommentBody(op.PreviousBody) && op.PreviousBody != op.SummaryBody &&
			ok && (strings.HasPrefix(old, "## Review status · ") || strings.HasPrefix(old, "## Review status\n")) &&
			summary.PreservesArchive(old, payload)
	case "delete", "minimize":
		bot, ok := strings.CutSuffix(strings.ToLower(op.BotLogin), "[bot]")
		return ok && reportLogin.MatchString(bot) && validCommentBody(op.BotBody) && op.PreviousBody == "" &&
			op.SummaryID > 0 && op.CommentID > 0 && op.SummaryID != op.CommentID &&
			summary.HasArchive(payload, op.BotBody)
	}
	return false
}

func (op ReportOperation) receipt() ReportReceipt {
	return ReportReceipt{Action: op.Action, Actor: op.Actor, SummaryID: op.SummaryID, CommentID: op.CommentID,
		CheckID: op.CheckID, JobID: op.JobID, RunID: op.RunID, Attempt: op.Attempt}
}

func (r ReportReceipt) Matches(op ReportOperation) bool {
	want := op.receipt()
	if op.Action == "create" {
		if r.SummaryID <= 0 {
			return false
		}
		want.SummaryID = r.SummaryID
	}
	return want == r
}

func (g *GitHub) reportGateway(ctx context.Context, method string, payload []byte) (ForwardResponse, error) {
	if g.gatewayURL == "" || g.gatewayToken == "" {
		return ForwardResponse{}, &CommentRefusal{Status: http.StatusUnauthorized, Local: true}
	}
	timeout := 5 * time.Second
	if method == http.MethodPost {
		timeout = 95 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	address := strings.TrimSuffix(g.gatewayURL, "/api/github") + "/api/gateway/report"
	return g.once(ctx, method, address, payload, "")
}

// CheckReportGateway verifies, without writing, that this client can apply
// one report action, as CheckCommentGateway does for comments.
func (g *GitHub) CheckReportGateway(ctx context.Context) error {
	if g.gatewayURL == "" {
		if g.authToken() == "" {
			return errNoCredential
		}
		return nil
	}
	r, err := g.reportGateway(ctx, http.MethodGet, nil)
	if err != nil {
		return err
	}
	if r.Status != http.StatusNoContent || r.Header.Get("X-CRQ-Report-Once") != "1" {
		return errors.New("expected an authenticated report gateway")
	}
	return nil
}

// ApplyReportOnce returns a zero receipt on error. Only a concrete,
// validated CommentRefusal proves that the gateway did not write.
func (g *GitHub) ApplyReportOnce(ctx context.Context, op ReportOperation) (ReportReceipt, error) {
	if !op.Valid() {
		return ReportReceipt{}, &CommentRefusal{Status: http.StatusBadRequest, Local: true}
	}
	if g.gatewayURL == "" {
		receipt, err := g.ForwardReportOnce(ctx, op)
		if refused, ok := err.(*CommentRefusal); ok && refused.Valid() {
			return ReportReceipt{}, refused
		}
		if err != nil || !receipt.Matches(op) {
			return ReportReceipt{}, ErrReportUnconfirmed
		}
		return receipt, nil
	}
	body, err := json.Marshal(op)
	if err != nil {
		return ReportReceipt{}, err
	}
	r, err := g.reportGateway(ctx, http.MethodPost, body)
	if err != nil {
		if refused, ok := err.(*CommentRefusal); ok && refused.Valid() {
			return ReportReceipt{}, refused
		}
		return ReportReceipt{}, errors.Join(ErrReportUnconfirmed, err)
	}
	if r.Header.Get("X-CRQ-Report-Once") == "1" && len(r.Header.Values("X-CRQ-Report-Once")) == 1 && len(r.Header.Values("X-CRQ-Report-Outcome")) == 1 {
		switch r.Header.Get("X-CRQ-Report-Outcome") {
		case "refused":
			var refusal CommentRefusal
			if reportProof(r.Body, &refusal) && r.Status == refusal.Status && refusal.Valid() {
				return ReportReceipt{}, &refusal
			}
		case "confirmed":
			var receipt ReportReceipt
			if r.Status == http.StatusOK && reportProof(r.Body, &receipt) && receipt.Matches(op) {
				return receipt, nil
			}
		}
	}
	return ReportReceipt{}, ErrReportUnconfirmed
}

// A duplicated or unknown outcome field cannot prove a rejected write.
// The gateway uses the same typed encoding with optional indentation.
func reportProof(raw []byte, out any) bool {
	var compact bytes.Buffer
	if json.Compact(&compact, raw) != nil || json.Unmarshal(raw, out) != nil {
		return false
	}
	want, err := json.Marshal(out)
	return err == nil && bytes.Equal(compact.Bytes(), want)
}
