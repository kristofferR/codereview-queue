package writer

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

type reportRequest struct {
	Repo    string `json:"repo"`
	PR      int    `json:"pr"`
	Apply   string `json:"apply,omitempty"`
	Confirm string `json:"confirm,omitempty"`
}

type reportOption struct {
	v3.ReportGrant
	Body    string `json:"body,omitempty"`
	BotBody string `json:"bot_body,omitempty"`
}

type reportView struct {
	v3.Target
	Actor             string          `json:"actor"`
	Summary           string          `json:"summary,omitempty"`
	SummaryID         int64           `json:"summary_id,omitempty"`
	RerunsUnavailable bool            `json:"reruns_unavailable,omitempty"`
	Actions           []reportOption  `json:"actions,omitempty"`
	Pending           *v3.ReportGrant `json:"pending,omitempty"`
	Digest            string          `json:"digest,omitempty"`
	Receipt           uint64          `json:"receipt,omitempty"`
	Result            *report.Result  `json:"result,omitempty"`
}

func (q reportRequest) validate() error {
	if !v3.ValidRepo(q.Repo) || q.PR <= 0 || q.Apply != "" && q.Confirm != "" {
		return errors.New("report needs one PR and at most one of --apply or --confirm")
	}
	for _, digest := range []string{q.Apply, q.Confirm} {
		if digest == "" {
			continue
		}
		if len(digest) != 64 || strings.ToLower(digest) != digest {
			return errors.New("expected a full lowercase report digest")
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return errors.New("invalid report digest")
		}
	}
	return nil
}

func reportCommand(ctx context.Context, dir string, args []string, out io.Writer) error {
	usage := errors.New("usage: crq report REPO PR [--apply DIGEST | --confirm DIGEST]")
	if len(args) < 2 || len(args)%2 != 0 {
		return usage
	}
	repo, pr, err := parseTarget(args[0], args[1])
	if err != nil {
		return err
	}
	q := reportRequest{Repo: repo, PR: pr}
	fields := map[string]*string{"--apply": &q.Apply, "--confirm": &q.Confirm}
	for i := 2; i < len(args); i += 2 {
		field := fields[args[i]]
		if field == nil || *field != "" || args[i+1] == "" {
			return usage
		}
		*field = args[i+1]
	}
	if err := q.validate(); err != nil {
		return err
	}
	body, err := json.Marshal(q)
	if err != nil {
		return err
	}
	var reply bytes.Buffer
	if err := request(ctx, filepath.Join(dir, "control.sock"), http.MethodPost, "/api/report", body, &reply); err != nil {
		return err
	}
	var view reportView
	if err := json.Unmarshal(reply.Bytes(), &view); err != nil || view.Repo != repo || view.PR != pr {
		return errors.New("invalid report acknowledgement, inspect the pending receipt before applying anything")
	}
	if _, err := reply.WriteTo(out); err != nil {
		return err
	}
	if q.Apply != "" || q.Confirm != "" {
		if view.Result == nil || view.Digest != cmp.Or(q.Apply, q.Confirm) || view.Receipt == 0 {
			return errors.New("missing report receipt, inspect the pending operation")
		}
		switch view.Result.Status {
		case report.Confirmed:
			return nil
		case report.Blocked:
			return errors.New("report was not sent, preview again before applying")
		default:
			return fmt.Errorf("report outcome uncertain, use report %s %d --confirm %s", repo, pr, view.Digest)
		}
	}
	return nil
}

func (c *control) reportRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/describe", func(w http.ResponseWriter, r *http.Request) {
		var text v3.ChangeText
		if !decodeRequest(w, r, &text) {
			return
		}
		ack(w, c.write(func(*v3.State, time.Time) (v3.Event, error) { return v3.Event{ChangeText: &text}, nil }))
	})
	mux.HandleFunc("POST /api/report", func(w http.ResponseWriter, r *http.Request) {
		var q reportRequest
		if !decodeRequest(w, r, &q) {
			return
		}
		if err := q.validate(); err != nil {
			respond(w, nil, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Minute)
		defer cancel()
		view, err := c.processReport(ctx, q)
		respond(w, view, err)
	})
}
