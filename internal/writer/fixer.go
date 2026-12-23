package writer

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

type fixer struct {
	dir, repo, host string
	model           autofix.Model
	prs             map[int]bool
	runner          string
	validator       string
	validatorID     string
	coverage        autofix.Coverage
	propagate       bool
	instructions    string       // that every fix gets
	wide            bool         // its entry is for an owner's repositories, or for all
	allowed         *fixerStatus // what may be chosen for it, from a fleet's file
}

// fixPause is how long the fixer waits after its first failed try, twice that
// after the second, and so on.
var fixPause = 5 * time.Minute

func (f fixer) Runner() string {
	return cmp.Or(f.runner, "t3")
}

func (f fixer) lockPath() string {
	return filepath.Join(f.dir, fmt.Sprintf("fixer-%x.lock", sha256.Sum256([]byte(f.repo))))
}

var errHasFixer = errors.New("this repository already has a fixer")

// fixerRuns reports whether a fixer has taken repo on this machine.
func (c *control) fixerRuns(repo string) bool {
	return c.dir != "" && errors.Is(checkFixerLock(fixer{dir: c.dir, repo: repo}.lockPath()), errHasFixer)
}

func (f *fixer) validate(publish bool) error {
	if err := f.validateRunner(); err != nil {
		return err
	}
	if publish != (f.validator != "") {
		return errors.New("automatic publication requires both --publish and --validate /path/to/check")
	}
	if f.propagate {
		if len(f.prs) < 2 || !publish || !autofix.IsValidationProfile(f.validator) {
			return errors.New("propagate requires an explicit PR list for the stack, publish and an isolated JSON validator")
		}
		if _, _, err := autofix.CommitAuthor(); err != nil {
			return err
		}
	}
	var err error
	f.validatorID, f.coverage, err = autofix.ValidateForRepoWithCoverage(f.validator, f.repo)
	return err
}

func fixerCommand(ctx context.Context, dir string, args []string, out io.Writer) error {
	host, err := localHost()
	if err != nil {
		return err
	}
	if len(args) > 0 && (args[0] == "--fleet" || strings.HasPrefix(args[0], "--fleet=")) {
		return fixerFleetCommand(ctx, dir, host, args, out)
	}
	if dir == "" {
		return errWriterDir
	}
	if len(args) > 0 && args[0] == "log" {
		return fixLogCommand(ctx, dir, args[1:], out)
	}
	if len(args) == 0 || !v3.ValidRepo(strings.ToLower(args[0])) {
		return errors.New("usage: crq fixer OWNER/REPO --provider ID --model NAME [--prs N,N] [--once] [--publish --validate /path/to/check|checks] | --fleet /absolute/file.json [--once | --check | --check-host]")
	}
	f := fixer{dir: dir, repo: strings.ToLower(args[0]), host: host}
	fleet := fixerFleet{dir: dir, host: host}
	fs := flag.NewFlagSet("fixer", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.runner, "runner", "t3", "t3 or codex")
	fs.StringVar(&f.model.Provider, "provider", "", "T3 provider instance")
	fs.StringVar(&f.model.Name, "model", "", "T3 model")
	fs.StringVar(&f.model.Effort, "effort", "", "effort level or option=value")
	fs.IntVar(&fleet.concurrency, "concurrency", 1, "simultaneous fixes in this repository, from 1 to 4")
	fs.DurationVar(&fleet.interval, "interval", time.Minute, "time between scans")
	fs.BoolVar(&fleet.once, "once", false, "run one batch and wait for its results")
	publish := fs.Bool("publish", false, "publish verified local commits")
	fs.StringVar(&f.validator, "validate", "", "absolute path to a trusted validation program, or checks for those on GitHub")
	fs.Func("prs", "restrict this fixer to a list of pull request numbers", func(s string) error {
		if f.prs == nil {
			f.prs = make(map[int]bool)
		}
		for _, num := range strings.Split(s, ",") {
			_, pr, err := parseTarget(f.repo, strings.TrimSpace(num))
			if err != nil {
				return err
			}
			f.prs[pr] = true
		}
		return nil
	})
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 || fleet.concurrency < 1 || fleet.concurrency > 4 || fleet.interval < time.Second {
		return errors.New("fixer requires one repository, concurrency 1 to 4 and an interval of at least a second")
	}
	if err := f.validate(*publish); err != nil {
		return err
	}
	fleet.repos = []fixer{f}
	return fleet.run(ctx, out)
}

type fixResult struct {
	Repo        string `json:"repo"`
	PR          int    `json:"pr,omitempty"`
	Receipt     uint64 `json:"receipt,omitempty"`
	Phase       string `json:"phase,omitempty"`
	Next        string `json:"next,omitempty"`
	Problem     string `json:"error,omitempty"`
	skippedHead string
}

type fixCandidates struct {
	resume, launch []v3.Decision
	occupied       int
	problems       []fixResult
	excluded       []fixResult // by its file, which is no problem
}

func (f fixer) candidates(jobs []v3.Decision, active map[string]bool) fixCandidates {
	var batch fixCandidates
	problem := func(pr int, receipt uint64, err error) {
		batch.problems = append(batch.problems, fixResult{Repo: f.repo, PR: pr, Receipt: receipt, Phase: "needs_recovery", Problem: err.Error()})
	}
	for _, d := range jobs {
		p, w := d.Pull, d.Work
		if p.Repo != f.repo || active[p.Key()] {
			continue
		}
		// Count even operator-owned and out-of-scope sessions. A waiting
		// question, lost heartbeat or provider cooldown can still resume,
		// but the writer cannot launch an expired claim.
		if w != nil && !w.Acknowledged && w.Host == f.host && v3.AutomatedRunner(w.Runner) &&
			w.Phase != "finished" && w.Phase != "canceled" && w.Phase != "failed" && !(w.Phase == "claimed" && w.Expired) {
			batch.occupied++
		}
		if w != nil && !w.Acknowledged && v3.AutomatedRunner(w.Runner) {
			if w.Host == f.host {
				if due, err := f.due(d); err != nil {
					problem(p.PR, w.Receipt, err)
				} else if due {
					batch.resume = append(batch.resume, d)
				}
			}
			continue
		}
		if d.AutofixHost != f.host {
			continue
		}
		if f.prs != nil && !f.prs[p.PR] {
			if d.Action == "fix" && d.FixPlan != nil && eligibleFix(d) {
				batch.excluded = append(batch.excluded, fixResult{Repo: f.repo, PR: p.PR, Problem: "the fixer's file leaves this pull request out"})
			}
			continue
		}
		if w != nil && !w.Acknowledged && w.Runner == "stack" {
			if !f.propagate || !f.canConfirmStack(d) {
				problem(p.PR, w.Receipt, errors.New("inspect the pending publication with crq propagate before continuing"))
			} else {
				batch.resume = append(batch.resume, d)
			}
			continue
		}
		if w != nil && !w.Acknowledged {
			continue
		}
		if f.propagate && d.StackPlan != nil && f.ownsStack(*d.StackPlan, p.Target) {
			path := f.stackMarker(*d.StackPlan)
			if exists, err := fixRecord(path, nil); err != nil {
				problem(p.PR, 0, err)
			} else if exists {
				batch.problems = append(batch.problems, fixResult{Repo: p.Repo, PR: p.PR, Phase: "manual_review",
					Problem: "a stack validation attempt already exists, inspect " + filepath.Base(path)})
			} else {
				batch.launch = append(batch.launch, d)
			}
			continue
		}
		if d.Action != "fix" || d.FixPlan == nil || !eligibleFix(d) {
			continue
		}
		if w != nil && w.Head == p.Head && w.TryAgain() && time.Since(w.Updated) < time.Duration(d.FixPlan.Tries)*fixPause {
			continue
		}
		var reason string
		if _, err := f.choose(d); err != nil {
			reason = err.Error()
		} else if f.validator == autofix.OnGitHub && !p.Tested() {
			reason = "it " + noChecks
		} else if err := checkCoverage(f.coverage, d, f.Runner()); err != nil {
			reason = err.Error()
		} else if f.Runner() == "codex" {
			reason = d.ProposalBlocked
			if err := autofix.CheckSources(d); reason == "" && err != nil {
				reason = err.Error()
			}
		}
		if reason != "" {
			batch.problems = append(batch.problems, fixResult{Repo: p.Repo, PR: p.PR, Phase: "manual_review", Problem: reason})
			continue
		}
		// A thread stays open across a push. Do not fix our own publication
		// repeatedly while the next review has yet to see the new commit.
		if w != nil && v3.AutomatedRunner(w.Runner) && w.Pushed && w.Commit == p.Head &&
			!slices.ContainsFunc(d.Reviewers, func(r v3.ReviewerStatus) bool { return r.AnsweredHead == p.Head }) {
			continue
		}
		batch.launch = append(batch.launch, d)
	}
	return batch
}

// pushes reports whether this fixer may still publish a fix of d. Its file can
// have changed since the fix began.
func (f fixer) pushes(d v3.Decision) bool {
	return f.validator != "" && d.AutofixHost == f.host && (f.prs == nil || f.prs[d.Pull.PR])
}

// choose is the model for a fix: what somebody chose for the repository, or its
// entry's own. A choice that this machine's file does not allow stops the fix.
// Nothing else ever takes its place.
func (f fixer) choose(d v3.Decision) (autofix.Model, error) {
	m := f.model
	if d.FixPlan == nil || f.allowed == nil {
		return m, nil
	}
	chosen := d.FixPlan.Fixes
	if err := f.allowed.allows(f.repo, chosen); err != nil {
		return m, err
	}
	if chosen.Model != "" && chosen.Model != m.Name {
		m.Name, m.Effort = chosen.Model, ""
	}
	if chosen.Effort != "" {
		m.Effort = chosen.Effort
	}
	if f.Runner() == "codex" {
		return m, m.ValidateCodex()
	}
	return m, m.Validate()
}

func (f fixer) canReconcile(d v3.Decision, m fixerReceipt) (bool, error) {
	w := d.Work
	granted := !w.PublishUntil.IsZero()
	if m.Validator == "" || m.Validator != f.validatorID || w.CancelRequested && !granted || w.Dirty || w.Commit == "" {
		return false, nil
	}
	if granted {
		if w.PolicyRevision != d.PolicyRevision {
			return false, errors.New("policy changed after publication was granted, reconcile the receipt manually")
		}
		var validated string
		if present, err := fixRecord(f.markerPath(w.Receipt)+".validated", &validated); err != nil || !present || validated != w.Commit {
			return false, errors.Join(errors.New("no matching validation record for the grant"), err)
		}
		return !w.Pushed || !d.Unverified, nil
	}
	return !w.Pushed && sameFix(d, w.Work), nil
}

func eligibleFix(d v3.Decision) bool {
	if d.Unverified || d.AutofixBlocked != "" || d.Hold != "" || d.PolicyRevision == 0 || !autofix.ManagedBranch(d.Pull) {
		return false
	}
	for _, finding := range d.Findings {
		if strings.HasPrefix(finding.ID, "thread-reply:") {
			return false
		}
	}
	return true
}
