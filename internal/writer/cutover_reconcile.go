package writer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

type v2ReceiptCheck struct {
	v3.Target
	IDs         []int64 `json:"ids"`
	Reason      string  `json:"reason"`
	CancelPrior string  `json:"cancel_prior,omitempty"`
}

func reconcileV2Command(args []string) (string, string, []byte, error) {
	usage := errors.New("expected reconcile-v2 REPO PR [HEAD --ids ID,... --reason TEXT [--cancel-prior DIGEST]]")
	if len(args) < 2 {
		return "", "", nil, usage
	}
	repo, pr, err := parseTarget(args[0], args[1])
	if err != nil {
		return "", "", nil, err
	}
	const path = "/api/reconcile-v2"
	if len(args) == 2 {
		return "GET", fmt.Sprintf("%s?repo=%s&pr=%d", path, url.QueryEscape(repo), pr), nil, nil
	}
	req := v2ReceiptCheck{Target: v3.Target{Repo: repo, PR: pr, Head: args[2]}}
	fs := flag.NewFlagSet("reconcile-v2", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	ids := fs.String("ids", "", "comma-separated v2 comment IDs")
	fs.StringVar(&req.Reason, "reason", "", "how the old review commands were verified")
	fs.StringVar(&req.CancelPrior, "cancel-prior", "", "confirm the listed superseded reviews were canceled")
	if fs.Parse(args[3:]) != nil || fs.NArg() != 0 || req.Head == "" || strings.TrimSpace(req.Reason) == "" {
		return "", "", nil, usage
	}
	for raw := range strings.SplitSeq(*ids, ",") {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return "", "", nil, usage
		}
		req.IDs = append(req.IDs, id)
	}
	slices.Sort(req.IDs)
	body, err := json.Marshal(req)
	return "POST", path, body, err
}

// Guard local mutations only. A historical journal can contain a valid
// pre-upgrade release. Checking the reason alone would also trap operator holds.
func needsV2Check(s *v3.State, key string) bool {
	return s.Imported != nil && s.Imported.FenceID != "" && s.Imported.Jobs[key].Uncertain &&
		s.Jobs[key] != nil && s.Jobs[key].Hold == v3.ImportedCommandHold
}

func checkV2Hold(s *v3.State, h *v3.Hold) error {
	if h != nil && (h.ReconciledV2 || h.CancelPrior != "") {
		return errors.New("only reconcile-v2 can verify imported commands")
	}
	if h != nil && needsV2Check(s, h.Key()) {
		return fmt.Errorf("verify the imported commands with reconcile-v2 %s %d before changing this hold", h.Repo, h.PR)
	}
	return nil
}

type v2ReceiptView struct {
	v3.Target
	Commands    []v3.ImportedCommand `json:"commands"`
	IDs         []int64              `json:"ids"`
	HeldInV2    bool                 `json:"held_in_v2"`
	Verified    bool                 `json:"verified_head"`
	Refresh     bool                 `json:"needs_receipt_refresh,omitempty"`
	Pending     []v3.PendingReview   `json:"pending_reviews,omitempty"`
	PriorRuns   []v3.ImportedRun     `json:"prior_runs,omitempty"`
	CancelPrior string               `json:"cancel_prior,omitempty"`
}

func inspectV2Receipts(s *v3.State, key string) (v2ReceiptView, error) {
	if !needsV2Check(s, key) {
		return v2ReceiptView{}, errors.New("no unresolved imported command hold on this PR")
	}
	old, j := s.Imported.Jobs[key], s.Jobs[key]
	view := v2ReceiptView{Target: j.Pull.Target, HeldInV2: old.Hold, Verified: j.VerifiedHead(), Refresh: s.NeedsV2Refresh(key)}
	// Journals retain the original command IDs but not v2's enqueue
	// timestamp. Include every command that lacks a time or head witness.
	for _, cmd := range old.Commands {
		if cmd.Head == "" || cmd.At.IsZero() {
			view.Commands = append(view.Commands, cmd)
			view.IDs = append(view.IDs, cmd.ID)
		}
	}
	for _, review := range s.PendingReviews() {
		if review.Key() == key {
			view.Pending = append(view.Pending, review)
		}
	}
	view.PriorRuns, view.CancelPrior, _ = s.V2Cancellation(key)
	return view, nil
}

func (c *control) registerV2Reconciliation(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/reconcile-v2", func(w http.ResponseWriter, r *http.Request) {
		repo, pr := target(r)
		c.readJSON(w, func(s *v3.State, _ time.Time) (any, error) {
			return inspectV2Receipts(s, v3.Key(repo, pr))
		})
	})
	mux.HandleFunc("POST /api/reconcile-v2", func(w http.ResponseWriter, r *http.Request) {
		var req v2ReceiptCheck
		if !decodeRequest(w, r, &req) {
			return
		}
		err := c.reconcileV2(r.Context(), req)
		respond(w, map[string]bool{"reconciled": true, "held": true}, err)
	})
}

func (c *control) reconcileV2(ctx context.Context, req v2ReceiptCheck) error {
	if !c.agentEnabled(req.Repo) || len(req.IDs) == 0 || strings.TrimSpace(req.Reason) == "" {
		return errors.New("reconciliation requires an active repository, every command ID and the verification evidence")
	}
	// A legacy cutoff repair keeps the original hold and invalidates the
	// snapshot. The second pass runs only after another complete observation.
	for range 2 {
		refresh, err := c.reconcileV2Pass(ctx, req)
		if err != nil || !refresh {
			return err
		}
		req.CancelPrior = "" // only the first record may cancel the inspected set
	}
	return errors.New("receipt history changed, inspect reconcile-v2 again")
}

func (c *control) reconcileV2Pass(ctx context.Context, req v2ReceiptCheck) (bool, error) {
	if err := c.intake.Refresh(ctx, req.Repo, req.PR); err != nil {
		return false, err
	}
	if err := c.active.check(ctx, req.Target, false); err != nil {
		return false, err
	}
	var refresh bool
	err := c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
		view, err := inspectV2Receipts(s, req.Key())
		if err != nil {
			return v3.Event{}, err
		}
		if !view.Verified || view.Target != req.Target || !slices.Equal(view.IDs, req.IDs) {
			return v3.Event{}, errors.New("verify the current GitHub head and the exact imported comment IDs")
		}
		h := &v3.Hold{Target: req.Target, Reason: v3.ImportedCommandHold, ReconciledV2: true, CancelPrior: req.CancelPrior}
		refresh = view.Refresh
		if refresh {
			return v3.Event{Hold: h}, nil
		}
		// Hold text is visible on the dashboard. Fingerprint the operator's
		// evidence without publishing it. Approval to resume is a separate
		// action, even when the original hold only covered these commands.
		proof, err := json.Marshal(req)
		if err != nil {
			return v3.Event{}, err
		}
		reason := fmt.Sprintf("v2 commands reconciled (evidence SHA-256 %x), explicit unhold required", sha256.Sum256(proof))
		if view.HeldInV2 {
			reason = "preserved v2 hold, inspect the frozen export before releasing. " + reason
		}
		h.Reason = reason
		return v3.Event{Hold: h}, nil
	})
	return refresh, err
}
