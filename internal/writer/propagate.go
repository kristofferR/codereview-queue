package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

type stackRequest struct {
	Repo        string         `json:"repo"`
	PR          int            `json:"pr"`
	Publish     *v3.StackGrant `json:"publish,omitempty"`
	Confirm     string         `json:"confirm,omitempty"`
	Disposition string         `json:"disposition,omitempty"`
}

type stackView struct {
	v3.Target
	Enabled   bool           `json:"enabled"`
	Plan      *v3.StackPlan  `json:"plan,omitempty"`
	PlanError string         `json:"plan_error,omitempty"`
	Grant     *v3.StackGrant `json:"grant,omitempty"`
	Receipt   uint64         `json:"receipt,omitempty"`
	Digest    string         `json:"digest,omitempty"`
	Until     time.Time      `json:"publish_until,omitzero"`
	Released  bool           `json:"released,omitempty"`
	Outcome   string         `json:"outcome,omitempty"`
}

// Publishing is restricted to the configured fixer. The operator command
// inspects and settles an existing grant, without sending anything to Git.
func propagateCommand(ctx context.Context, dir string, args []string, out io.Writer) error {
	usage := errors.New("usage: crq-v3 propagate REPO PR [--confirm DIGEST | --dispose DIGEST --reason TEXT]")
	if len(args) < 2 {
		return usage
	}
	repo, pr, err := parseTarget(args[0], args[1])
	if err != nil {
		return err
	}
	q := stackRequest{Repo: repo, PR: pr}
	switch {
	case len(args) == 2:
	case len(args) == 4 && args[2] == "--confirm" && args[3] != "":
		q.Confirm = args[3]
	case len(args) == 6 && args[2] == "--dispose" && args[3] != "" && args[4] == "--reason" && strings.TrimSpace(args[5]) != "":
		q.Confirm, q.Disposition = args[3], args[5]
	default:
		return usage
	}
	v, err := q.call(ctx, dir)
	if err != nil {
		return err
	}
	return printJSON(out, v)
}

func (q stackRequest) call(ctx context.Context, dir string) (stackView, error) {
	var v stackView
	b, err := json.Marshal(q)
	if err != nil {
		return v, err
	}
	var buf bytes.Buffer
	if err := request(ctx, filepath.Join(dir, "control.sock"), http.MethodPost, "/api/propagate", b, &buf); err != nil {
		return v, err
	}
	want := "confirmed"
	if q.Disposition != "" {
		want = "disposed"
	}
	if json.Unmarshal(buf.Bytes(), &v) != nil || v.Repo != q.Repo || v.PR != q.PR ||
		q.Publish != nil && (!v.Enabled || v.Released || v.Grant == nil || *v.Grant != *q.Publish || v.Digest != q.Publish.Digest() || v.Receipt == 0 || v.Until.IsZero()) ||
		q.Confirm != "" && (!v.Released || v.Digest != q.Confirm || v.Receipt == 0 || v.Outcome != want) {
		return stackView{}, errors.New("invalid stack acknowledgement, inspect the original grant")
	}
	return v, nil
}

func (c *control) configurePropagation(names string) error {
	if names == "" {
		return nil
	}
	allowed := make(map[string]bool)
	for _, name := range strings.Split(names, ",") {
		repo := strings.ToLower(strings.TrimSpace(name))
		if c.inactive(repo, "--allow-propagation") {
			continue
		}
		if !v3.ValidRepo(repo) || allowed[repo] || !c.agentEnabled(repo) || c.fixHosts[repo] == "" || !v3.AutomatedRunner(c.runner(repo)) {
			return errors.New("--allow-propagation needs distinct active repositories with --allow-autofix")
		}
		allowed[repo] = true
	}
	c.propagate = allowed
	return nil
}

func (c *control) stackRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/propagate", func(w http.ResponseWriter, r *http.Request) {
		var q stackRequest
		if !decodeRequest(w, r, &q) {
			return
		}
		v, err := c.stackOperation(r.Context(), q)
		respond(w, v, err)
	})
}

func (c *control) stackOperation(ctx context.Context, q stackRequest) (stackView, error) {
	if !v3.ValidRepo(q.Repo) || q.PR <= 0 || q.Publish != nil && q.Confirm != "" || q.Confirm == "" && q.Disposition != "" {
		return stackView{}, errors.New("expected a single PR and one stack operation")
	}
	var v stackView
	var err error
	key := v3.Key(q.Repo, q.PR)
	view := func(s *v3.State) {
		j := s.Jobs[key]
		if j == nil {
			err = errors.New("no observed child PR")
			return
		}
		v = stackView{Target: j.Pull.Target, Enabled: c.propagate[q.Repo]}
		if w, status := j.StackPublication(); w != nil {
			v.Grant, v.Receipt, v.Until = w.Propagation, w.Receipt, w.PublishUntil
			v.Digest, v.Released, v.Outcome = w.Propagation.Digest(), w.Acknowledged, status
		}
	}
	c.store.Read(func(s *v3.State) {
		view(s)
		if err == nil && (v.Grant == nil || v.Released) && q.Confirm == "" {
			if plan, planErr := s.PlanStack(v.Target, time.Now().UTC()); planErr == nil {
				v.Plan = &plan
				v.Enabled = v.Enabled && plan.Host == c.fixHosts[q.Repo] && plan.Runner == c.runner(q.Repo)
			} else if v.Grant == nil || q.Publish != nil {
				err = planErr
			} else {
				v.PlanError = planErr.Error()
			}
		}
	})
	if err != nil || q.Publish == nil && q.Confirm == "" {
		return v, err
	}

	var e v3.Propagation
	if q.Publish != nil {
		if !v.Enabled || v.Plan == nil || *v.Plan != q.Publish.StackPlan {
			return stackView{}, errors.New("stack approval disabled or changed during validation")
		}
		e.StackGrant = *q.Publish
	} else {
		if q.Disposition == "" && v.Digest == q.Confirm && v.Outcome == "confirmed" {
			return v, nil // the first confirmation may have lost its response
		}
		if v.Grant == nil || v.Digest != q.Confirm || v.Released {
			return stackView{}, errors.New("expected the current pending stack digest")
		}
		e = v3.Propagation{StackGrant: *v.Grant, Receipt: v.Receipt, Disposition: q.Disposition}
	}

	// A changed or detached parent can make normal verification impossible.
	// Only a reasoned disposition after expiry can release such a grant.
	if q.Disposition == "" {
		if !c.agentEnabled(q.Repo) || c.active.check == nil {
			return stackView{}, errors.New("verifying a publication needs an active writer")
		}
		publish := q.Publish != nil
		if _, err := c.verifyChain(ctx, v.Target, publish, nil, v.Grant); err != nil {
			return stackView{}, err
		}
		if err := c.active.check(ctx, e.Parent, publish); err != nil {
			return stackView{}, fmt.Errorf("verify parent ownership: %w", err)
		}
	}
	// State.Check compares both revisions and the eligible plan under the
	// journal lock. Unrelated observations can continue during verification.
	_, err = c.commitAndRead(func(s *v3.State, now time.Time) (v3.Event, error) {
		if ctx.Err() != nil {
			return v3.Event{}, ctx.Err()
		}
		return v3.Event{Propagation: &e}, nil
	}, view)
	return v, err
}
