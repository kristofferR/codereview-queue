package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

type fixer struct {
	dir, repo, host string
	model           autofix.Model
	prs             map[int]bool
	concurrency     int
	interval        time.Duration
	once            bool
	validator       string
	validatorID     string
}

func fixerCommand(ctx context.Context, dir string, args []string, out io.Writer) error {
	if len(args) == 0 || !v3.ValidRepo(strings.ToLower(args[0])) {
		return errors.New("usage: crq-v3 fixer OWNER/REPO --provider ID --model NAME [--prs N,N] [--once] [--publish --validate /path/to/check]")
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		return errors.New("cannot identify this fixer host")
	}
	f := fixer{dir: dir, repo: strings.ToLower(args[0]), host: strings.ToLower(host)}
	fs := flag.NewFlagSet("fixer", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.model.Provider, "provider", "", "T3 provider instance")
	fs.StringVar(&f.model.Name, "model", "", "T3 model")
	fs.StringVar(&f.model.Effort, "effort", "", "effort level or option=value")
	fs.IntVar(&f.concurrency, "concurrency", 1, "simultaneous fixes in this repository, from 1 to 4")
	fs.DurationVar(&f.interval, "interval", time.Minute, "time between scans")
	fs.BoolVar(&f.once, "once", false, "run one batch and wait for its results")
	publish := fs.Bool("publish", false, "publish verified local commits")
	fs.StringVar(&f.validator, "validate", "", "absolute path to a trusted validation program")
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
	if fs.NArg() != 0 || f.concurrency < 1 || f.concurrency > 4 || f.interval < time.Second {
		return errors.New("fixer requires one repository, concurrency 1 to 4 and an interval of at least a second")
	}
	if err := f.model.Validate(); err != nil {
		return err
	}
	if *publish != (f.validator != "") {
		return errors.New("automatic publication requires both --publish and --validate /path/to/check")
	}
	if f.validator != "" {
		if f.validatorID, err = autofix.ValidateForRepo(f.validator, f.repo); err != nil {
			return err
		}
	}
	if _, err := autofix.Local(dir, 1); err != nil {
		return err
	}
	lock, err := lockFixer(filepath.Join(dir, fmt.Sprintf("fixer-%x.lock", sha256.Sum256([]byte(f.repo)))))
	if err != nil {
		return err
	}
	defer lock.Close()
	return f.run(ctx, out)
}

type fixResult struct {
	Repo    string `json:"repo"`
	PR      int    `json:"pr,omitempty"`
	Receipt uint64 `json:"receipt,omitempty"`
	Phase   string `json:"phase,omitempty"`
	Next    string `json:"next,omitempty"`
	Problem string `json:"error,omitempty"`
}

// Keep following long-running threads while other slots refill. A crash
// leaves the writer receipt and local attempt record for the next process.
func (f fixer) run(ctx context.Context, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	active := make(map[int]bool)
	results := make(chan fixResult, f.concurrency)
	last := make(map[int]fixResult)
	var failed error
	report := func(r fixResult) error {
		if last[r.PR] == r {
			return nil
		}
		last[r.PR] = r
		if f.once && r.Problem != "" {
			failed = errors.Join(failed, fmt.Errorf("%s receipt %d: %s", v3.Key(f.repo, r.PR), r.Receipt, r.Problem))
		}
		return json.NewEncoder(out).Encode(r)
	}
	tick := time.NewTimer(0)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			batch, err := f.scan(ctx, active)
			if err != nil {
				if f.once {
					return err
				}
				if err := report(fixResult{Repo: f.repo, Problem: err.Error()}); err != nil {
					return err
				}
			} else {
				delete(last, 0)
			}
			for _, problem := range batch.problems {
				if err := report(problem); err != nil {
					return err
				}
			}
			for _, d := range batch.jobs {
				active[d.Pull.PR] = true
				workers.Go(func() {
					r := fixResult{Repo: f.repo, PR: d.Pull.PR}
					if err := f.process(ctx, d, &r); err != nil {
						r.Problem = err.Error()
					}
					results <- r
				})
			}
			if f.once {
				if len(active) == 0 {
					if failed != nil {
						return failed
					}
					return report(fixResult{Repo: f.repo, Phase: "idle"})
				}
			} else {
				tick.Reset(f.interval)
			}
		case r := <-results:
			delete(active, r.PR)
			if err := report(r); err != nil {
				return err
			}
			if f.once && len(active) == 0 {
				return failed
			}
		}
	}
}

type fixBatch struct {
	jobs     []v3.Decision
	problems []fixResult
}

func (f fixer) scan(ctx context.Context, active map[int]bool) (fixBatch, error) {
	var buf bytes.Buffer
	if err := request(ctx, filepath.Join(f.dir, "control.sock"), "GET", "/api/overview", nil, &buf); err != nil {
		return fixBatch{}, err
	}
	var view snapshot
	if err := json.Unmarshal(buf.Bytes(), &view); err != nil {
		return fixBatch{}, err
	}
	if view.FixHosts[f.repo] != f.host {
		return fixBatch{}, errors.New("the writer has not enabled this repository on this fixer host")
	}
	return f.selectJobs(view, active), nil
}

func (f fixer) selectJobs(view snapshot, active map[int]bool) fixBatch {
	var resume, launch []v3.Decision
	var batch fixBatch
	problem := func(pr int, receipt uint64, err error) {
		batch.problems = append(batch.problems, fixResult{Repo: f.repo, PR: pr, Receipt: receipt, Phase: "needs_recovery", Problem: err.Error()})
	}
	occupied := len(active)
	for _, d := range view.Jobs {
		p, w := d.Pull, d.Work
		if p.Repo != f.repo || active[p.PR] {
			continue
		}
		if w != nil && w.Phase == "claimed" && w.Expired {
			// The writer can no longer start this receipt. Keep the stack
			// reserved for recovery without charging another active slot.
			continue
		}
		// Count even operator-owned and out-of-scope T3 sessions. A waiting
		// question, lost heartbeat or provider cooldown can still resume.
		if w != nil && !w.Acknowledged && w.Host == f.host && w.Runner == "t3" &&
			w.Phase != "finished" && w.Phase != "canceled" && w.Phase != "failed" {
			occupied++
		}
		if f.prs != nil && !f.prs[p.PR] || d.AutofixHost != f.host {
			continue
		}
		if w != nil && !w.Acknowledged {
			if w.Host == f.host && w.Runner == "t3" && w.Phase != "failed" && w.Phase != "canceled" {
				m, err := f.marker(w.Work)
				if err != nil {
					problem(p.PR, w.Receipt, err)
					continue
				}
				if m == nil {
					continue
				}
				if w.Phase == "finished" {
					ok, err := f.canReconcile(d, *m)
					if err != nil {
						problem(p.PR, w.Receipt, err)
					}
					if !ok {
						continue
					}
				}
				resume = append(resume, d)
			}
			continue
		}
		if w != nil && w.Head == p.Head || d.Action != "fix" || d.PolicyRevision != view.PolicyRevision || !eligibleFix(d) {
			continue
		}
		// A thread stays open across a push. Do not fix our own publication
		// repeatedly while the next review has yet to see the new commit.
		if w != nil && w.Runner == "t3" && w.Pushed && w.Commit == p.Head &&
			!slices.ContainsFunc(d.Reviewers, func(r v3.ReviewerStatus) bool { return r.AnsweredHead == p.Head }) {
			continue
		}
		if m, err := f.readMarker(p.Target); err != nil {
			problem(p.PR, 0, err)
		} else if m == nil {
			launch = append(launch, d)
		}
	}
	slots := max(0, f.concurrency-len(active))
	resume = resume[:min(slots, len(resume))]
	spare := min(max(0, f.concurrency-occupied), slots-len(resume), len(launch))
	batch.jobs = append(resume, launch[:spare]...)
	return batch
}

func (f fixer) canReconcile(d v3.Decision, m fixerReceipt) (bool, error) {
	w := d.Work
	if m.Validator == "" || m.Validator != f.validatorID || w.CancelRequested || w.Dirty || w.Commit == "" {
		return false, nil
	}
	path := f.markerPath(w.Target)
	if !w.PublishUntil.IsZero() {
		var validated string
		if present, err := fixRecord(path+".validated", &validated); err != nil || !present || validated != w.Commit {
			return false, errors.Join(errors.New("no matching validation record for the grant"), err)
		}
		if w.Pushed {
			return d.Pull.Head == w.Commit && !d.Unverified, nil
		}
		// An ambiguous send gets one read-only check. After that, normal
		// discovery will reselect this receipt only if its commit appears.
		checked, err := fixRecord(path+".rechecked", nil)
		return !checked && err == nil, err
	}
	spent, err := fixRecord(path+".publish", nil)
	return err == nil && !spent && !w.Pushed && sameFix(d, w.Work), err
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
