package writer

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// A preview never spends. An admission must name its exact policy and
// comparison base as well as the job, reviewer and idempotency key.
type reviewerIntent struct {
	v3.Request
	ID       string `json:"id"`
	Take     bool   `json:"take,omitempty"`
	Revision uint64 `json:"policy_revision,omitempty"`
	Base     string `json:"base,omitempty"`
	// Dismissed is what the preview gave the model.
	Dismissed []v3.Dismissal `json:"dismissed,omitempty"`
}

type reviewerTicket struct {
	v3.Receipt
	Base     string    `json:"base,omitempty"`
	Revision uint64    `json:"policy_revision,omitempty"`
	Until    time.Time `json:"until,omitzero"`
	Pending  bool      `json:"pending,omitempty"`
	// Dismissed goes to the model as well, so a preview shows it.
	Dismissed []v3.Dismissal `json:"dismissed,omitempty"`
}

func (c *control) reviewerGrant(ctx context.Context, in reviewerIntent) (reviewerTicket, error) {
	var ticket reviewerTicket
	if in.ID == "" || in.Take && (in.Revision == 0 || in.Base == "") {
		return ticket, errors.New("model review needs a request ID and a preview before taking work")
	}
	// Repeat the same check after any watched PR refresh. A concurrent take
	// can change queue order, consume a slot or record this very request.
	choose := func(s *v3.State, now time.Time) (v3.Event, error) {
		if old, ok := s.Receipt(in.ID); ok {
			if old.Request != in.Request {
				return v3.Event{}, errors.New("request ID belongs to a different review")
			}
			old.Replayed = true
			ticket = reviewerTicket{Receipt: old, Pending: slices.Contains(s.PendingReviews(), v3.PendingReview{Request: old.Request, Handoff: old.Handoff})}
			return v3.Event{}, errUnchanged
		}
		if !s.Native() && (s.Imported != nil || c.active != nil) {
			return v3.Event{}, errors.New("model reviews require a standalone v3 policy")
		}
		cfg := s.Policy.Reviewers[in.Reviewer]
		if cfg.Model == "" || cfg.Command != "" || cfg.Login != "" {
			return v3.Event{}, errors.New("choose a model reviewer without a GitHub identity or trigger")
		}
		j := s.Jobs[in.Key()]
		if j == nil || j.Pull.Target != in.Target || j.Pull.BaseHead == "" ||
			in.Take && (j.Pull.BaseHead != in.Base || in.Revision != s.PolicyRevision || !slices.Equal(s.Dismissed(in.Request), in.Dismissed)) {
			return v3.Event{}, errors.New("review target, base, policy or dismissed findings changed, preview the current assignment")
		}
		watched := c.intake != nil && c.intake.Watches(in.Repo)
		if watched != j.HasSnapshot() || watched && (!j.VerifiedHead() || j.Pull.HeadRepo != in.Repo) {
			return v3.Event{}, errors.New("model review needs a verified same-repository head and an active watch")
		}
		event := v3.Event{Request: &in.Request, RequestID: in.ID, ReviewBase: j.Pull.BaseHead, At: now, Version: v3.JournalVersion}
		ticket = reviewerTicket{Base: j.Pull.BaseHead, Revision: s.PolicyRevision, Receipt: v3.Receipt{Offer: v3.Offer{Request: in.Request, ReviewerConfig: cfg}},
			Dismissed: s.Dismissed(in.Request)}
		return event, nil
	}
	var err error
	c.store.Read(func(s *v3.State) {
		var event v3.Event
		event, err = choose(s, time.Now().UTC())
		if err == nil {
			err = s.Check(event)
		}
	})
	if errors.Is(err, errUnchanged) {
		return ticket, nil
	}
	if err != nil || !in.Take {
		return ticket, err
	}
	var verified uint64
	if c.intake != nil && c.intake.Watches(in.Repo) {
		verified, err = c.verifyStack(ctx, in.Target, false, nil)
		if err != nil {
			return reviewerTicket{}, err
		}
	}
	_, err = c.commitAndRead(func(s *v3.State, now time.Time) (v3.Event, error) {
		if ctx.Err() != nil {
			return v3.Event{}, ctx.Err()
		}
		e, err := choose(s, now)
		if err == nil && verified != 0 && !verifiedChain(s, in.Target, verified) {
			return v3.Event{}, errors.New("review changed during verification, recheck the PR")
		}
		return e, err
	}, func(s *v3.State) {
		ticket.Handoff = s.Seq
		ticket.Until, ticket.Pending = s.ReviewSlot(in.Request, s.Now)
	})
	if errors.Is(err, errUnchanged) {
		return ticket, nil
	}
	return ticket, err
}
