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

	"github.com/kristofferR/codereview-queue/internal/gh/summary"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

type reportPermissions struct {
	summaries, cleanup, reruns map[string]bool
}

func (p reportPermissions) allows(repo, kind string) bool {
	switch kind {
	case report.Create, report.Update:
		return p.summaries[repo]
	case report.Minimize, report.Delete:
		return p.cleanup[repo]
	case report.Rerun:
		return p.reruns[repo]
	}
	return false
}

func (c *control) configureReports(ctx context.Context, summaries, cleanup, reruns string) error {
	var permissions reportPermissions
	for _, flag := range []struct {
		name, value string
		dest        *map[string]bool
	}{
		{"--allow-reports", summaries, &permissions.summaries},
		{"--allow-cleanup", cleanup, &permissions.cleanup},
		{"--allow-reruns", reruns, &permissions.reruns},
	} {
		if flag.value == "" {
			continue
		}
		repos := map[string]bool{}
		for _, name := range strings.Split(flag.value, ",") {
			repo := strings.ToLower(strings.TrimSpace(name))
			if !v3.ValidRepo(repo) || repos[repo] || !c.agentEnabled(repo) {
				return fmt.Errorf("%s needs a list of distinct watched repositories owned by this active writer", flag.name)
			}
			repos[repo] = true
		}
		*flag.dest = repos
	}
	if summaries != "" || cleanup != "" || reruns != "" {
		client, ok := c.active.client.(github.ReportClient)
		if !ok || c.active.check == nil || client.CheckReportGateway(ctx) != nil {
			return errors.New("report permissions require the authenticated single-attempt report gateway")
		}
	}
	c.reports = permissions
	return nil
}

type reportRequest struct {
	Repo    string `json:"repo"`
	PR      int    `json:"pr"`
	Model   string `json:"model,omitempty"`
	Apply   string `json:"apply,omitempty"`
	Confirm string `json:"confirm,omitempty"`
}

type reportOption struct {
	v3.ReportGrant
	Enabled       bool   `json:"enabled"`
	RequiresModel bool   `json:"requires_model,omitempty"`
	Body          string `json:"body,omitempty"`
	BotBody       string `json:"bot_body,omitempty"`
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
	if q.Model != "" {
		if _, err := summary.Note(q.Model); err != nil || strings.ToLower(q.Model) == q.Model || strings.Contains(strings.ToLower(q.Model), "manually approved") {
			return errors.New("--model needs the actual model's full display name including its variant")
		}
	}
	return nil
}

func reportCommand(ctx context.Context, dir string, args []string, out io.Writer) error {
	usage := errors.New("usage: crq-v3 report REPO PR [--model NAME] [--apply DIGEST | --confirm DIGEST]")
	if len(args) < 2 || len(args)%2 != 0 {
		return usage
	}
	repo, pr, err := parseTarget(args[0], args[1])
	if err != nil {
		return err
	}
	q := reportRequest{Repo: repo, PR: pr}
	fields := map[string]*string{"--model": &q.Model, "--apply": &q.Apply, "--confirm": &q.Confirm}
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
