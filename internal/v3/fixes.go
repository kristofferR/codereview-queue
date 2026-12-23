package v3

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
)

// Outcomes of an unattended fix that did not end with a push, in the fixer's
// own word. No text of a worker belongs in the journal.
const (
	OutcomeSetup     = "setup"     // it never came to the model
	OutcomeWorker    = "worker"    // the model did not finish
	OutcomeUnusable  = "unusable"  // its answer could not be used
	OutcomeChecks    = "checks"    // its commit did not pass
	OutcomeRestarted = "restarted" // the fixer ended while it ran
	OutcomeOutdated  = "outdated"  // the pull request or its base changed meanwhile
	OutcomeNothing   = "nothing"   // it found nothing to change
	OutcomeKept      = "kept"      // its commit stays on the machine
)

var outcomes = map[string]string{
	OutcomeSetup:     "Its checkout could not be prepared.",
	OutcomeWorker:    "The model did not finish.",
	OutcomeUnusable:  "The model's answer could not be used.",
	OutcomeChecks:    "Its commit did not pass the checks.",
	OutcomeRestarted: "The fixer was restarted.",
	OutcomeOutdated:  "The pull request changed meanwhile.",
	OutcomeNothing:   "It changed nothing.",
	OutcomeKept:      "Its commit is only on the fixer's machine, somebody has to push it.",
}

// TryAgain reports a settled fix after which another one can go better.
func (w Work) TryAgain() bool {
	return AutomatedRunner(w.Runner) && w.Acknowledged && again(w.Outcome)
}

// again reports an outcome after which another try can go better.
func again(outcome string) bool {
	return outcome != "" && outcome != OutcomeNothing && outcome != OutcomeKept
}

// Fix is one unattended fix of a pull request, also after it is settled.
type Fix struct {
	Receipt uint64    `json:"receipt"`
	Head    string    `json:"head"`
	Runner  string    `json:"runner"`
	Machine string    `json:"machine"`
	Model   string    `json:"model,omitempty"`
	Effort  string    `json:"effort,omitempty"`
	Thread  string    `json:"thread,omitempty"`
	Started time.Time `json:"started,omitzero"`
	Ended   time.Time `json:"ended,omitzero"`
	// Result is running, pushed, nothing, failed, asked or interrupted.
	Result  string `json:"result"`
	Text    string `json:"text"`
	Commit  string `json:"commit,omitempty"`
	Outcome string `json:"outcome,omitempty"`
}

const keepFixes = MaxFixAttempts // as many as the count of tries can need

// fix is what w says as an unattended fix.
func (w Work) fix() Fix {
	f := Fix{Receipt: w.Receipt, Head: w.Head, Runner: w.Runner, Machine: w.Host, Model: w.Model, Effort: w.Effort, Thread: w.ThreadID,
		Started: w.Claimed, Ended: w.Ended, Commit: w.Commit, Outcome: w.Outcome}
	n := ""
	if w.assignment != nil && len(w.assignment.findings) > 0 {
		n = count(len(w.assignment.findings), "finding")
	}
	switch {
	case w.Pushed:
		f.Result, f.Text = "pushed", "Pushed a commit."
		if n != "" {
			f.Text = "Pushed a commit for " + n + "."
		}
	case w.Outcome == OutcomeNothing || w.Outcome == "" && w.Phase == "finished" && w.Commit == "" && !w.Dirty:
		f.Result, f.Text = "nothing", outcomes[OutcomeNothing]
	case w.Outcome == OutcomeRestarted:
		f.Result, f.Text = "interrupted", outcomes[w.Outcome]
	case w.Outcome != "":
		f.Result, f.Text = "failed", outcomes[w.Outcome]
	case w.Phase == "question":
		f.Result, f.Text = "asked", "It asked a question."
	case w.Phase == "canceled" || w.CancelRequested:
		f.Result, f.Text = "interrupted", "Somebody stopped it."
	case w.Phase == "finished" && w.Dirty:
		f.Result, f.Text = "failed", "It left changes on its machine that are not committed."
	case w.Phase == "failed" || w.Acknowledged:
		f.Result, f.Text = "failed", "It did not finish."
	case w.Phase == "finished":
		f.Result, f.Text, f.Ended = "running", "crq checks its commit.", time.Time{}
	default:
		f.Result, f.Text = "running", "Working on it."
		if n != "" {
			f.Text = "Working on " + n + "."
		}
	}
	return f
}

// retire keeps a fix when another claim takes its place. Older journals replay
// without it, so they come out the same as from their snapshots.
func (s *State) retire(j *Job) {
	if w := j.Work; w != nil && AutomatedRunner(w.Runner) && s.version >= 28 {
		j.fixes = append(j.fixes, w.fix())
		j.fixes = slices.Clone(j.fixes[max(0, len(j.fixes)-keepFixes):])
	}
}

// Fixes lists the unattended fixes of a pull request, the latest first.
func (j *Job) Fixes() []Fix {
	out := slices.Clone(j.fixes)
	if w := j.Work; w != nil && AutomatedRunner(w.Runner) {
		out = append(out, w.fix())
	}
	slices.Reverse(out)
	return out
}

// tries counts the unattended fixes in a row that led to head: on that commit,
// or on the one before it, if that fix pushed it. A commit by anybody else ends
// the row. last is the latest of them.
func (j *Job) tries(head string) (n int, last Fix) {
	for _, f := range j.Fixes() {
		if f.Head != head && (f.Result != "pushed" || f.Commit != head) {
			break
		}
		if head = f.Head; n == 0 {
			last = f
		}
		n++
	}
	return n, last
}

// FixPlan is how a pull request would be fixed unattended now.
type FixPlan struct {
	Fixes
	Tries int `json:"tries"` // so far, in a row
	last  Fix
}

// GaveUp says why no fixer tries again until somebody looks, or nothing.
func (p FixPlan) GaveUp() string {
	switch {
	case p.Tries == 0 || p.last.Ended.IsZero(): // or the last one still runs
		return ""
	case p.Tries < p.Attempts && (p.last.Result == "pushed" || again(p.last.Outcome)):
		return ""
	case p.Tries == 1:
		return "The fixer tried once. " + p.last.Text
	}
	return fmt.Sprintf("The fixer tried %d times. %s", p.Tries, p.last.Text)
}

func (s *State) fixPlan(j *Job) *FixPlan {
	if !s.Native() || !s.mayAutofix(j.Pull.Repo) {
		return nil
	}
	p := &FixPlan{Fixes: appliesTo(s.repos, j.Pull.Repo).Fixes}
	p.Tries, p.last = j.tries(j.Pull.Head)
	return p
}

// seriousEnough reports whether an unattended fix starts for what is open. A
// failed check, a conflict and a finding without a severity always count. It
// reads what the reviewers wrote, so it is never part of a replay: a later
// version may read the same text differently.
func (s *State) seriousEnough(j *Job, d Decision, from string) bool {
	if from == FixSeverities[0] || len(d.Findings) == 0 || d.Pull.Conflict || len(d.Pull.checks("fail")) > 0 {
		return true
	}
	severity := map[string]string{}
	for i := range j.History {
		r := &j.History[i]
		login := strings.ToLower(s.Policy.Reviewers[r.Reviewer].Login)
		if len(r.Findings) == 1 && strings.HasPrefix(r.Findings[0].ID, "thread:") { // its text is about nothing else
			severity[r.Findings[0].ID] = dialect.ReviewLabelsFor(login, r.Body).Severity
			continue
		}
		if len(r.Findings) == 0 {
			continue
		}
		for _, item := range dialect.ListedFindings(login, r.Body) {
			for _, f := range r.Findings {
				if f.Path == item.Path && f.Line == item.Line && f.Title == item.Title &&
					(severity[f.ID] == "" || dialect.RankSeverity(item.Severity) > dialect.RankSeverity(severity[f.ID])) {
					severity[f.ID] = item.Severity
				}
			}
		}
	}
	return slices.ContainsFunc(d.Findings, func(f Finding) bool {
		found := severity[f.ID]
		return found == "" || found == dialect.SeverityUnknown || dialect.RankSeverity(found) >= dialect.RankSeverity(from)
	})
}
