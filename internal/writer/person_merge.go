package writer

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

type merging struct {
	Pulls  []v3.Target `json:"pulls"`
	Method string      `json:"method,omitempty"`
}

type mergeResult struct {
	Key    string `json:"key"`
	Result string `json:"result"` // merged, accepted, refused or unknown
	Text   string `json:"text"`
}

// personMerge waits for the sender, which is the only one to merge anything.
type personMerge struct {
	merge v3.Merge
	reply chan mergeSent
}

// mergeSent is the receipt of a merge that was sent, or why it was not.
type mergeSent struct {
	receipt uint64
	refused string
}

const (
	// GitHub works out what the last merge did to the next pull request.
	mergeRechecks = 5
	mergeRecheck  = 3 * time.Second
	// Most merges are through in a few seconds, and the next one needs to see it.
	mergeWait = 30 * time.Second
)

// mergePulls merges one after the other. A refusal does not stop the next.
func (c *control) mergePulls(ctx context.Context, in merging) (any, error) {
	if len(in.Pulls) == 0 || len(in.Pulls) > 100 || in.Method != "" && !v3.ValidMergeMethod(in.Method) {
		return nil, errors.New("name the pull requests, and merge, squash or rebase")
	}
	if c.active == nil || c.merges == nil {
		return nil, notNow(errors.New("this server does not merge"))
	}
	results := []mergeResult{}
	for _, t := range in.Pulls {
		if t.Head == "" {
			return nil, errors.New("name the commit of each pull request that you looked at")
		}
	}
	for _, t := range in.Pulls {
		results = append(results, c.mergePull(ctx, t, in.Method))
	}
	return map[string]any{"results": results}, nil
}

func (c *control) mergePull(ctx context.Context, t v3.Target, method string) mergeResult {
	refuse := func(why string) mergeResult { return mergeResult{t.Key(), "refused", report.Sentence(why)} }
	var m v3.Merge
	var turn v3.Turn
	look := func() error {
		err := error(errUnknown)
		c.store.Read(func(s *v3.State) {
			t.Repo = s.CurrentRepo(t.Repo)
			j, now := s.Jobs[t.Key()], time.Now().UTC()
			if j == nil {
				return
			}
			var d v3.Decision
			if d, err = s.Why(t.Repo, t.PR, now); err != nil {
				return
			}
			if method == "" {
				method = s.MergeMethod(t.Repo)
			}
			m = v3.Merge{Target: j.Pull.Target, Base: j.Pull.BaseBranch, Method: method, Person: true}
			if j.Pull.Closed {
				err = errors.New("it is closed already")
				return
			}
			turn = s.Turn(d, now)
		})
		return err
	}
	for try := 0; ; try++ {
		if err := look(); err != nil {
			return refuse(err.Error())
		}
		if method == "" {
			return refuse("this repository has no merge method of its own, so choose one")
		}
		if err := c.intake.RefreshOnce(ctx, t.Repo, t.PR); err != nil {
			return refuse("GitHub could not be read, so nothing was done")
		}
		if err := look(); err != nil {
			return refuse(err.Error())
		}
		if t.Head != m.Head {
			return refuse("it has a newer commit than the one you looked at")
		}
		if turn.Code != "merge_check" && turn.Code != "reading" || try == mergeRechecks {
			break
		}
		select {
		case <-ctx.Done():
			return refuse("the page went away before it was its turn")
		case <-time.After(mergeRecheck):
		}
	}
	ask := personMerge{merge: m, reply: make(chan mergeSent, 1)}
	select {
	case <-ctx.Done():
		return refuse("the page went away before it was its turn")
	case c.merges <- ask:
	}
	select {
	case <-ctx.Done():
		return mergeResult{t.Key(), "unknown", "The page went away. The pull request shows what happened."}
	case sent := <-ask.reply:
		if sent.receipt == 0 {
			return refuse(sent.refused)
		}
		return c.mergeOutcome(ctx, m, sent.receipt)
	}
}

// mergeOutcome waits a while for what the sender finds out.
func (c *control) mergeOutcome(ctx context.Context, m v3.Merge, receipt uint64) mergeResult {
	patience := time.After(mergeWait)
	for {
		c.mu.Lock()
		change := c.changed
		c.mu.Unlock()
		var last v3.MergeRecord
		c.store.Read(func(s *v3.State) {
			if r := s.LastMerge(m.Key()); r != nil && r.Receipt == receipt {
				last = *r
			}
		})
		switch last.Status {
		case v3.MergeMerged:
			return mergeResult{m.Key(), "merged", "Merged with " + m.Method + "."}
		case v3.MergeBlocked:
			return mergeResult{m.Key(), "refused", report.Sentence(last.Reason)}
		}
		select {
		case <-change:
			continue
		case <-ctx.Done():
		case <-patience:
		}
		if last.Status == v3.MergeAccepted {
			return mergeResult{m.Key(), "accepted", "GitHub is merging it."}
		}
		return mergeResult{m.Key(), "unknown", "GitHub's answer was lost. crq finds out and does not send it again."}
	}
}

// mergeFor runs in the sender goroutine, like every other merge. It sends one
// and leaves the outcome to settleMerges, because every other request waits.
func (c *control) mergeFor(ctx context.Context, m v3.Merge) mergeSent {
	refuse := func(why string) mergeSent { return mergeSent{refused: why} }
	client, ok := c.active.client.(mergeClient)
	if !ok {
		return refuse("this server cannot merge")
	}
	if c.mergeNext == nil {
		c.mergeNext = map[string]time.Time{}
	}
	latest := func() (receipt uint64) {
		c.store.Read(func(s *v3.State) {
			if last := s.LastMerge(m.Key()); last != nil {
				receipt = last.Receipt
			}
		})
		return receipt
	}
	before := latest()
	err := c.mergeOne(ctx, client, m)
	var refusal *gh.MergeRefusal
	if errors.As(err, &refusal) {
		return refuse(refusal.Reason)
	}
	receipt := latest()
	if receipt == before { // nothing was reserved, so nothing was sent
		why := "it changed a moment ago, so look at it again"
		c.store.Read(func(s *v3.State) {
			if _, blocked := s.CheckMerge(m, time.Now().UTC()); blocked != nil {
				why = blocked.Error()
			}
		})
		if err != nil {
			why = "GitHub could not be read, so nothing was done"
		}
		return refuse(why)
	}
	return mergeSent{receipt: receipt}
}

// together makes one record of what belongs together.
func together(events []v3.Event) (v3.Event, error) {
	switch len(events) {
	case 0:
		return v3.Event{}, errUnchanged
	case 1:
		return events[0], nil
	}
	return v3.Event{Batch: slices.Clone(events)}, nil
}
