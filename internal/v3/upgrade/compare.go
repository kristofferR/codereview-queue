package upgrade

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/dispatch"
)

// Change is something the new journal would do or say differently.
type Change struct {
	Pull   string `json:"pull"`
	What   string `json:"what"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// Compare asks the old journals and the new one the same questions at the
// same moment. No answer may change, and nothing may be requested that an
// old journal would not request itself.
//
// The old writers learned of each other's requests from 2.x just before they
// sent one. Their journals are told first, so that is not reported as a
// change, and neither is waiting for a slot another one of them has. The
// sources are not usable as journals afterwards.
func Compare(sources []Source, after *v3.State, now time.Time) []Change {
	var changes []Change
	note := func(pull, what string, before, now any) {
		b, a := fmt.Sprint(before), fmt.Sprint(now)
		if b != a {
			changes = append(changes, Change{pull, what, b, a})
		}
	}
	ready := map[v3.Request]bool{}
	seen := map[string]bool{}
	asked := map[string]map[string]bool{} // reviewer to the journals waiting for it
	for _, src := range sources {
		for _, r := range src.State.PendingReviews() {
			if asked[r.Reviewer] == nil {
				asked[r.Reviewer] = map[string]bool{}
			}
			asked[r.Reviewer][src.Name] = true
		}
	}
	for _, src := range sources {
		for name := range src.State.Policy.Reviewers {
			later(src.State.Until, name, after.Until[name])
			later(src.State.Last, name, after.Last[name])
			if c := src.State.NextCommand(name, now); c != nil {
				ready[c.Request] = true
			}
		}
		for _, key := range src.State.Keys() {
			seen[key] = true
			pull := src.State.Jobs[key].Pull
			old, err := src.State.Why(pull.Repo, pull.PR, now)
			if err != nil {
				note(key, "decision", "", err)
				continue
			}
			d, err := after.Why(pull.Repo, pull.PR, now)
			if err != nil {
				note(key, "decision", old.Action, err)
				continue
			}
			for i := range d.Reviewers {
				r := &d.Reviewers[i]
				j := slices.IndexFunc(old.Reviewers, func(was v3.ReviewerStatus) bool { return was.Name == r.Name && was.Status == "ready" })
				others := len(asked[r.Name])
				if asked[r.Name][src.Name] {
					others--
				}
				if j < 0 || r.Status != "capacity" || others == 0 {
					continue
				}
				r.Status = old.Reviewers[j].Status
				if old.Action == "review" && d.Action == "wait" {
					d.Action = old.Action
				}
			}
			// crq learned of more reviewers. Hinting at one asks nobody.
			d.Suggestions = slices.DeleteFunc(d.Suggestions, func(name string) bool {
				_, known := src.State.Policy.Reviewers[name]
				return !known
			})
			compareDecision(old, d, func(what string, before, now any) { note(key, what, before, now) })
			// An agent holds this claim. It must get the same answer.
			if w := old.Work; w != nil && !w.Acknowledged && w.Runner == "manual" {
				was, errBefore := src.State.ManualDecision(pull.Repo, pull.PR, now, w.Host, w.Receipt)
				is, errAfter := after.ManualDecision(pull.Repo, pull.PR, now, w.Host, w.Receipt)
				note(key, "claim", claim(was, errBefore), claim(is, errAfter))
			}
		}
	}
	// The new journal has to recognize every request that was posted.
	type sent struct {
		v3.Request
		at time.Time
	}
	text := map[sent]string{}
	for _, c := range after.Commands() {
		text[sent{c.Request, c.ReservedAt}], _ = dispatch.RequestBody(c)
	}
	for _, src := range sources {
		for _, c := range src.State.Commands() {
			was, _ := dispatch.RequestBody(c)
			note(c.Key(), c.Reviewer+" request", was, text[sent{c.Request, c.ReservedAt}])
		}
	}
	for _, key := range after.Keys() {
		if !seen[key] {
			note(key, "decision", "", "new")
		}
	}
	for _, name := range slices.Sorted(maps.Keys(after.Policy.Reviewers)) {
		// Reviewers with a shared slot answered to several journals, so which
		// of their next requests goes first is not a change.
		if c := after.NextCommand(name, now); c != nil && !ready[c.Request] {
			note(c.Key(), "would ask "+name, "nothing", "a review of "+c.Head)
		}
	}
	return changes
}

func claim(d v3.Decision, err error) string {
	if err != nil {
		return err.Error()
	}
	if d.Work == nil {
		return d.Action
	}
	return fmt.Sprintf("%s, receipt %d, assigned %t, covers findings %t", d.Action, d.Work.Receipt, d.Work.Assigned, d.Work.CoversFindings)
}

func moment(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "none"
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// compareDecision looks at facts only. Sentences may be worded differently.
func compareDecision(old, d v3.Decision, note func(what string, before, now any)) {
	note("action", old.Action, d.Action)
	note("hold", old.Hold != "", d.Hold != "")
	note("started", moment(&old.StartedAt), moment(&d.StartedAt))
	note("unverified", old.Unverified, d.Unverified)
	note("reviewed heads", old.ReviewedHeads, d.ReviewedHeads)
	note("head limit", old.MaxReviewRounds, d.MaxReviewRounds)
	note("one pass", old.OnePass, d.OnePass)
	note("confirmation", moment(&old.ConfirmationAfter), moment(&d.ConfirmationAfter))
	note("findings", titles(old.Findings), titles(d.Findings))
	note("dismissals", len(old.Resolutions), len(d.Resolutions))
	note("suggestions", strings.Join(old.Suggestions, " "), strings.Join(d.Suggestions, " "))
	note("reviewers", reviewerNames(old.Reviewers), reviewerNames(d.Reviewers))
	for _, was := range old.Reviewers {
		i := slices.IndexFunc(d.Reviewers, func(r v3.ReviewerStatus) bool { return r.Name == was.Name })
		if i < 0 {
			continue // named above
		}
		is := d.Reviewers[i]
		note(was.Name, reviewer(was), reviewer(is))
		// Each reviewer now has its own window, which starts when it was
		// asked and rests while it cannot be. It may only get longer.
		before, now := was.Due(old.Deadline), is.Due(d.Deadline)
		if was.AnsweredHead == "" && now != nil && (before == nil || now.Before(*before)) {
			note(was.Name+" deadline", moment(before), moment(now))
		}
	}
	if (old.Work == nil) != (d.Work == nil) {
		note("claim", old.Work != nil, d.Work != nil)
	} else if old.Work != nil {
		b, a := old.Work.Work, d.Work.Work
		b.PolicyRevision, a.PolicyRevision = 0, 0
		if !reflect.DeepEqual(publicWork(b), publicWork(a)) {
			note("claim", fmt.Sprintf("%+v", publicWork(b)), fmt.Sprintf("%+v", publicWork(a)))
		}
	}
}

func publicWork(w v3.Work) string {
	return strings.Join([]string{w.Key(), w.Head, w.Host, fmt.Sprint(w.Receipt), w.Runner, w.Phase, moment(&w.Updated), w.Commit, w.BaseHead,
		fmt.Sprint(w.Dirty, w.Pushed, w.Acknowledged, w.CancelRequested, w.Attempts)}, " ")
}

func titles(findings []v3.Finding) string {
	ids := make([]string, len(findings))
	for i, f := range findings {
		ids[i] = f.ID + "@" + f.Head
	}
	return strings.Join(ids, " ")
}

func reviewerNames(list []v3.ReviewerStatus) string {
	out := make([]string, len(list))
	for i, r := range list {
		out[i] = r.Name
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// reviewer leaves out what only explains, or names a rule or a receipt.
func reviewer(r v3.ReviewerStatus) string {
	return fmt.Sprintf("%s stage=%d must=%t once=%t if_out=%s %s, asked %s, observed %s, answered at %s, retry %s, slot %t",
		r.Mode, r.Stage, r.MustAnswer, r.Once, r.IfOut, r.Status, moment(&r.RequestedAt), moment(&r.ObservedAt), r.AnsweredHead,
		moment(&r.RetryAfter), r.InFlight)
}
