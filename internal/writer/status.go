package writer

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func statusLine(data []byte, single bool, out io.Writer) error {
	var parts []string
	stamp := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	if single {
		var d v3.Decision
		if err := json.Unmarshal(data, &d); err != nil {
			return err
		}
		parts = append(parts, d.Pull.Key()+"@"+d.Pull.Head, d.Action, d.Reason)
		if d.AutofixHost != "" {
			parts = append(parts, "fix host "+d.AutofixHost)
		}
		if d.AutofixBlocked != "" {
			parts = append(parts, d.AutofixBlocked)
		}
		if w := d.Work; w != nil && !w.Acknowledged {
			parts = append(parts, fmt.Sprintf("%s on %s (receipt %d, updated %s)", w.Phase, w.Host, w.Receipt, stamp(w.Updated)))
			if w.Commit != "" {
				where := "local"
				if w.Pushed {
					where = "observed on GitHub"
				}
				parts = append(parts, w.Commit+" "+where)
			}
		}
		for _, r := range d.Reviewers {
			if r.Notice != nil {
				parts = append(parts, r.Name+" "+r.Notice.Message)
			}
			switch {
			case r.Status == "requested" || r.Status == "cooldown":
				parts = append(parts, r.Name+" "+r.Reason)
			case r.Account != nil || r.Status == "not_asked":
				parts = append(parts, r.Name+" "+r.Status+": "+r.Reason)
			}
		}
		if d.RecheckAt != nil {
			parts = append(parts, "recheck "+stamp(*d.RecheckAt))
		}
		parts = append(parts, fmt.Sprintf("event %d, policy %d", d.Sequence, d.PolicyRevision))
	} else {
		var view snapshot
		if err := json.Unmarshal(data, &view); err != nil {
			return err
		}
		var open, ready, attention, workers int
		for _, d := range view.Jobs {
			if !d.Pull.Closed {
				open++
			}
			switch d.Action {
			case "done":
				ready++
			case "fix", "blocked", "advance":
				attention++
			}
			if d.Work != nil && !d.Work.Acknowledged {
				workers++
			}
		}
		parts = append(parts, fmt.Sprintf("%d open, %d ready, %d need attention, %d outstanding fixes", open, ready, attention, workers))
		if st := view.Intake; st != nil {
			failed := 0
			for _, r := range st.Repositories {
				if r.Issue != "" {
					failed++
				}
			}
			parts = append(parts, fmt.Sprintf("%d scan failures, %d failed PR reads, %d queued", failed, len(st.ReadFailures), st.PollPending+st.WebhookPending))
			if !st.BlockedUntil.IsZero() {
				parts = append(parts, "reads paused until "+stamp(st.BlockedUntil))
			}
		} else {
			parts = append(parts, "local only")
		}
	}
	_, err := fmt.Fprintln(out, oneLine(strings.Join(parts, " · ")))
	return err
}

// statusTable is every open pull request in one line each, those that need
// somebody first.
func statusTable(data []byte, out io.Writer) error {
	var view snapshot
	if err := json.Unmarshal(data, &view); err != nil {
		return err
	}
	order := []string{"blocked", "fix", "advance", "review", "wait", "done"}
	jobs := slices.DeleteFunc(view.Jobs, func(d v3.Decision) bool { return d.Pull.Closed })
	slices.SortStableFunc(jobs, func(a, b v3.Decision) int {
		return cmp.Or(cmp.Compare(slices.Index(order, a.Action), slices.Index(order, b.Action)), cmp.Compare(a.Pull.Repo, b.Pull.Repo), cmp.Compare(a.Pull.PR, b.Pull.PR))
	})
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, d := range jobs {
		why := d.Reason
		if d.Hold != "" {
			why = "on hold: " + d.Hold
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", d.Pull.Key(), d.Action, oneLine(why))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	return statusLine(data, false, out)
}

// oneLine keeps a title or a reason from moving the cursor.
func oneLine(text string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)), " ")
}
