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
		if d.Whose != nil {
			parts = append(parts, turnLabels[d.Whose.Turn]+": "+d.Whose.Reason)
		}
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
		counts := map[string]int{}
		var open, workers int
		for _, d := range view.Jobs {
			if !d.Pull.Closed {
				open++
			}
			if d.Whose != nil {
				counts[d.Whose.Turn]++
			}
			if d.Work != nil && !d.Work.Acknowledged {
				workers++
			}
		}
		line := fmt.Sprintf("%d open", open)
		for _, turn := range v3.Turns {
			if n := counts[turn]; n > 0 {
				line += fmt.Sprintf(", %d %s", n, turnLabels[turn])
			}
		}
		parts = append(parts, line, fmt.Sprintf("%d outstanding fixes", workers))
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

var turnLabels = map[string]string{
	v3.TurnYou: "your turn", v3.TurnNobody: "nobody on it", v3.TurnAgent: "agent",
	v3.TurnReviewer: "reviewer", v3.TurnGitHub: "github", v3.TurnParked: "parked",
}

// statusTable is every open pull request in one line each, by whose turn it
// is and the longest wait first.
func statusTable(data []byte, out io.Writer) error {
	var view snapshot
	if err := json.Unmarshal(data, &view); err != nil {
		return err
	}
	jobs := slices.DeleteFunc(view.Jobs, func(d v3.Decision) bool { return d.Pull.Closed })
	for i, d := range jobs {
		if d.Whose == nil { // crq serve is still the version before
			jobs[i].Whose = &v3.Turn{Turn: d.Action, Reason: d.Reason}
		}
	}
	slices.SortStableFunc(jobs, byTurn)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, d := range jobs {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", d.Pull.Key(), cmp.Or(turnLabels[d.Whose.Turn], d.Whose.Turn), waited(view.Now, d.Whose.Since), oneLine(d.Whose.Reason))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	return statusLine(data, false, out)
}

// byTurn sorts explained decisions of open pull requests.
func byTurn(a, b v3.Decision) int {
	return cmp.Or(cmp.Compare(slices.Index(v3.Turns, a.Whose.Turn), slices.Index(v3.Turns, b.Whose.Turn)),
		cmp.Compare(b.Priority, a.Priority), compareSince(a.Whose.Since, b.Whose.Since),
		cmp.Compare(a.Pull.Repo, b.Pull.Repo), cmp.Compare(a.Pull.PR, b.Pull.PR))
}

// compareSince puts a wait that nobody knows the start of last.
func compareSince(a, b time.Time) int {
	if a.IsZero() != b.IsZero() {
		if a.IsZero() {
			return 1
		}
		return -1
	}
	return a.Compare(b)
}

func waited(now, since time.Time) string {
	switch d := now.Sub(since); {
	case since.IsZero():
		return ""
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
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
