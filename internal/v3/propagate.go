package v3

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// StackPlan binds the two adjacent PRs to the reviewed fix. Base is the
// parent's head before that fix, not the current tip of the stack's root.
type StackPlan struct {
	Target
	Branch         string `json:"branch"`
	DefaultBranch  string `json:"default_branch"`
	Stack          string `json:"stack"`
	StackBase      string `json:"stack_base"`
	Parent         Target `json:"parent"`
	ParentBranch   string `json:"parent_branch"`
	Base           string `json:"base"`
	MergedHead     string `json:"merged_head,omitempty"` // second parent of a confirmed earlier propagation
	ParentReceipt  uint64 `json:"parent_receipt"`
	Host           string `json:"host"`
	Runner         string `json:"runner"`
	Revision       uint64 `json:"revision"`
	ParentRevision uint64 `json:"parent_revision"`
	PolicyRevision uint64 `json:"policy_revision"`
}

type StackGrant struct {
	StackPlan
	Commit    string `json:"commit"`
	Validator string `json:"validator_sha256"`
}

func (g StackGrant) Digest() string {
	data, _ := json.Marshal(g)
	return fmt.Sprintf("%x", sha256.Sum256(append([]byte("crq:v3:stack:1\n"), data...)))
}

// An empty receipt requests a single grant. Subsequent events can only
// confirm the push or record an operator's disposition after lease expiry.
type Propagation struct {
	StackGrant
	Receipt     uint64 `json:"receipt,omitempty"`
	Disposition string `json:"disposition,omitempty"`
}

func (s *State) PlanStack(t Target, now time.Time) (StackPlan, error) {
	var empty StackPlan
	child := s.Jobs[t.Key()]
	if s.Imported == nil || s.Imported.FenceID == "" || !s.Imported.Contains(t.Repo) || slices.Contains(s.Imported.AutofixDisabled, t.Repo) ||
		child == nil || child.Pull.Target != t || !stackBranch(child) || !child.Pull.Behind || child.Pull.Merge != "fix" {
		return empty, errors.New("propagation needs an enabled, verified child behind its native stack parent")
	}
	p := child.Pull
	if s.workOwner(p) != nil || child.propagated[p.Head] || child.Work != nil && child.Work.Runner != "stack" {
		return empty, errors.New("stack is reserved or this child has already received work")
	}
	used := s.occupied(now)
	d := s.evaluate(child, now, used)
	if d.Action != "fix" || d.RestackOnto == nil || len(d.Findings) > 0 || d.Unverified || d.roundLimit() {
		return empty, errors.New("need an unambiguous stack parent, review budget and no open findings")
	}
	if required, err := s.reviewActivity(child, d, t, false); err != nil || !required {
		return empty, errors.New("child needs a required reviewer and no outstanding review")
	}
	parent := s.Jobs[d.RestackOnto.Key()]
	if !stackBranch(parent) || parent.Pull.Merge != "ready" || parent.Pull.DefaultBranch != p.DefaultBranch ||
		parent.Pull.StackBase != p.StackBase || parent.Pull.Head != p.BaseHead || parent.Pull.Branch != p.BaseBranch || parent.Pull.Head == p.Head {
		return empty, errors.New("parent branch is not verified at the expected stack base")
	}
	q, w := parent.Pull, parent.Work
	if w == nil || s.workOwner(q) != nil || child.propagated[q.Head] || !w.Acknowledged || !w.Pushed || w.Dirty || w.CancelRequested || w.Phase != "finished" ||
		w.PublishUntil.IsZero() || w.Commit != q.Head || w.Head == p.Head || w.Stack != p.Stack || w.Branch != q.Branch ||
		w.BaseBranch != q.BaseBranch || w.BaseHead != q.BaseHead || w.PolicyRevision != s.PolicyRevision {
		return empty, errors.New("parent needs an acknowledged automatic publication on the exact branch and policy")
	}
	if p.RecordedBase != "" && p.RecordedBase != w.Head {
		return empty, errors.New("child's recorded base does not match the start of the published parent fix")
	}
	runner, merged := w.Runner, ""
	if w.Runner == "stack" && w.stackConfirmed && w.Propagation != nil {
		runner, merged = w.Propagation.Runner, w.Propagation.Parent.Head
	}
	if !AutomatedRunner(runner) {
		return empty, errors.New("parent must be a worker fix or a confirmed propagation")
	}
	ready := s.evaluate(parent, now, used)
	// A candidate may have been reviewed before a rewind. A check's
	// completion alone cannot establish that the run started after the grant.
	cutoff := w.PublishUntil.Add(-PublishLease).Truncate(time.Second).Add(time.Second - time.Nanosecond)
	if ready.Action != "done" || !slices.ContainsFunc(ready.Reviewers, func(r ReviewerStatus) bool {
		if r.Mode != "required" || r.AnsweredHead != q.Head || (r.Status != "clean" && r.Status != "findings") {
			return false
		}
		a := parent.Rounds[q.Head].attempts[r.Name]
		return slices.ContainsFunc(a.updates, func(u reviewUpdate) bool {
			return u.result == r.Status && u.at.Equal(r.ObservedAt) &&
				(!u.check || !u.since.IsZero()) && u.after(cutoff)
		})
	}) {
		return empty, errors.New("parent fix requires a fresh review and all merge gates")
	}
	for _, j := range s.Jobs {
		b := j.Pull
		if b.Repo != t.Repo {
			continue
		}
		if b.PR != p.PR && b.Branch == p.Branch && !b.Closed || b.PR != q.PR && b.Branch == q.Branch && !b.Closed {
			return empty, errors.New("more than one open PR uses a stack branch")
		}
		if b.Stack == p.Stack && (j.Unverified || j.Hold != "" || j.HasImportedRuns() || s.PendingReport(b.Key()) != nil) {
			return empty, errors.New("stack needs verification or settlement before publication")
		}
	}
	for _, active := range s.PendingReviews() {
		if j := s.Jobs[active.Key()]; j != nil && j.Pull.Repo == p.Repo && j.Pull.Stack == p.Stack {
			return empty, errors.New("stack still has outstanding reviews")
		}
	}
	return StackPlan{
		Target: t, Branch: p.Branch, DefaultBranch: p.DefaultBranch, Stack: p.Stack, StackBase: p.StackBase,
		Parent: q.Target, ParentBranch: q.Branch, Base: w.Head, MergedHead: merged, ParentReceipt: w.Receipt, Host: w.Host, Runner: runner,
		Revision: child.Revision, ParentRevision: parent.Revision, PolicyRevision: s.PolicyRevision,
	}, nil
}

func stackBranch(j *Job) bool {
	if j == nil || !j.VerifiedHead() || j.Hold != "" {
		return false
	}
	p := j.Pull
	n, err := strconv.ParseUint(p.Stack, 10, 64)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != p.Stack || p.StackBase == "" ||
		!p.ManagedHead || p.HeadRepo != p.Repo || p.Closed || p.Draft || p.SkipReason != "" || p.ReviewBlocked || p.ObservationOnly || p.Conflict ||
		!commitRE.MatchString(p.Head) || !commitRE.MatchString(p.BaseHead) ||
		p.Branch == "" || p.DefaultBranch == "" || p.BaseBranch == "" || p.Branch == p.DefaultBranch || p.Branch == p.BaseBranch || p.Branch == p.StackBase {
		return false
	}
	for _, check := range p.Checks {
		if check.State != "pass" {
			return false
		}
	}
	for _, resolved := range j.threads {
		if !resolved {
			return false
		}
	}
	return true
}

func (s *State) checkPropagation(e Propagation, now time.Time) error {
	if e.Receipt == 0 {
		if e.Disposition != "" || !commitRE.MatchString(e.Commit) || e.Commit == e.Head || e.Commit == e.Base || e.Commit == e.Parent.Head ||
			!reportDigest.MatchString(e.Validator) {
			return errors.New("expected the exact merge candidate and validation profile digest")
		}
		plan, err := s.PlanStack(e.Target, now)
		if err != nil {
			return err
		}
		if plan != e.StackPlan {
			return errors.New("stack plan changed during validation")
		}
		return nil
	}
	j := s.Jobs[e.Key()]
	if j == nil || j.Work == nil || j.Work.Runner != "stack" || j.Work.Receipt != e.Receipt || j.Work.Acknowledged ||
		j.Work.Propagation == nil || *j.Work.Propagation != e.StackGrant {
		return errors.New("need the original pending propagation grant")
	}
	if e.Disposition != "" {
		if now.Before(j.Work.PublishUntil) || !utf8.ValidString(e.Disposition) || strings.TrimSpace(e.Disposition) == "" ||
			len(e.Disposition) > 512 || strings.ContainsAny(e.Disposition, "\r\n\x00") {
			return errors.New("manual reconciliation requires an expired lease and a short disposition")
		}
		return nil
	}
	p := j.Pull
	q := s.Jobs[e.Parent.Key()]
	parents, stale := s.StackParents(p)
	if !j.VerifiedHead() || stale || len(parents) == 0 || parents[0] != e.Parent || e.PolicyRevision != s.PolicyRevision ||
		!j.Work.Pushed || !p.ManagedHead || p.Head != e.Commit || p.Branch != e.Branch || p.HeadRepo != p.Repo || p.BaseBranch != e.ParentBranch || p.BaseHead != e.Parent.Head ||
		p.Stack != e.Stack || p.StackBase != e.StackBase || p.DefaultBranch != e.DefaultBranch || q == nil || !q.VerifiedHead() || q.Pull.Target != e.Parent ||
		q.childGrant != j.Work || q.Work == nil || q.Work.Receipt != e.ParentReceipt || q.Pull.BaseBranch != q.Work.BaseBranch || q.Pull.BaseHead != q.Work.BaseHead ||
		!q.Pull.ManagedHead || q.Pull.DefaultBranch != e.DefaultBranch ||
		q.Pull.Branch != e.ParentBranch || q.Pull.Stack != e.Stack || q.Pull.HeadRepo != p.Repo || q.Pull.StackBase != e.StackBase {
		return errors.New("verified child and parent do not match the granted stack update")
	}
	return nil
}

// StackPublication returns the last grant for this child and its recorded
// outcome. The caller may read the receipt only while holding the state lock.
func (j *Job) StackPublication() (*Work, string) {
	w := j.lastStack
	switch {
	case w == nil:
		return nil, ""
	case !w.Acknowledged:
		return w, "pending"
	case w.stackConfirmed:
		return w, "confirmed"
	default:
		return w, "disposed"
	}
}

func (s *State) acceptPropagation(e Propagation) {
	j := s.Jobs[e.Key()]
	parent := s.Jobs[e.Parent.Key()]
	if e.Receipt != 0 {
		j.Work.Acknowledged, j.Work.Updated = true, s.Now
		j.Work.stackConfirmed = e.Disposition == ""
		parent.childGrant = nil
		return
	}
	if j.propagated == nil {
		j.propagated = map[string]bool{}
	}
	j.propagated[e.Head], j.propagated[e.Parent.Head] = true, true
	j.Work = &Work{
		Target: e.Target, Host: e.Host, Receipt: s.Seq, Runner: "stack", Phase: "finished", Updated: s.Now,
		Commit: e.Commit, Stack: e.Stack, BaseHead: e.Parent.Head, Branch: e.Branch, BaseBranch: e.ParentBranch,
		PolicyRevision: s.PolicyRevision, PublishUntil: s.Now.Add(PublishLease), Propagation: &e.StackGrant,
	}
	j.lastStack, parent.childGrant = j.Work, j.Work
}
