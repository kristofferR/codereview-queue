package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

type fixerFleet struct {
	dir, host     string
	repos         []fixer // those this fixer has taken
	wide          []fixer // entries for an owner's repositories, or for all
	concurrency   int
	interval      time.Duration
	once          bool
	cursor        int
	inputMismatch map[string]fixResult
	unclaimed     map[string]string // why a fix ended before it was claimed
	status        fixerStatus       // what its file allows, with File only for a fleet
}

func (fleet *fixerFleet) overview(ctx context.Context) (snapshot, error) {
	var buf bytes.Buffer
	socket := filepath.Join(fleet.dir, "control.sock")
	if err := request(ctx, socket, "GET", "/api/overview", nil, &buf); err != nil {
		return snapshot{}, err
	}
	var view snapshot
	err := json.Unmarshal(buf.Bytes(), &view)
	return view, err
}

func (fleet *fixerFleet) entries() []fixer { return append(slices.Clone(fleet.repos), fleet.wide...) }

// covered lists the repositories that only a wide entry is for, once fixes are
// on there, or as long as a fix of this machine is open there.
func (fleet *fixerFleet) covered(view snapshot) []fixer {
	if len(fleet.wide) == 0 {
		return nil
	}
	repos := slices.Clone(view.Fixes)
	for _, d := range view.Jobs {
		if w := d.Work; w != nil && !w.Acknowledged && w.Host == fleet.host && v3.AutomatedRunner(w.Runner) {
			repos = append(repos, d.Pull.Repo)
		}
	}
	slices.Sort(repos)
	var out []fixer
	for _, repo := range slices.Compact(repos) {
		if slices.ContainsFunc(fleet.repos, func(f fixer) bool { return f.repo == repo }) {
			continue
		}
		owner, _, _ := strings.Cut(repo, "/")
		for _, name := range []string{owner + "/*", v3.Everywhere} {
			if i := slices.IndexFunc(fleet.wide, func(f fixer) bool { return f.repo == name }); i >= 0 {
				f := fleet.wide[i]
				f.repo, f.wide = repo, true
				out = append(out, f)
				break
			}
		}
	}
	return out
}

// One view supplies both the eligibility checks and the occupancy count.
// Count existing workers even if an administrator just disabled new starts.
func (fleet *fixerFleet) candidates(view snapshot, active map[string]bool) []fixCandidates {
	jobs := make(map[string][]v3.Decision, len(fleet.repos))
	for _, f := range fleet.repos {
		jobs[f.repo] = nil
	}
	for _, d := range view.Jobs {
		if _, allowed := jobs[d.Pull.Repo]; allowed {
			jobs[d.Pull.Repo] = append(jobs[d.Pull.Repo], d)
		}
	}
	queues := make([]fixCandidates, len(fleet.repos))
	for i, f := range fleet.repos {
		q := f.candidates(jobs[f.repo], active)
		// A pinned input mismatch cannot change until the commit or the
		// fixer's configured profile changes. Leave the slot for other PRs.
		q.launch = slices.DeleteFunc(q.launch, func(d v3.Decision) bool {
			prior := fleet.inputMismatch[d.Pull.Key()]
			if prior.skippedHead == "" || prior.skippedHead != d.Pull.Head || f.propagate && d.StackPlan != nil {
				return false
			}
			q.problems = append(q.problems, prior)
			return true
		})
		var problem string
		switch {
		case view.Host != f.host:
			problem = "run the fixer on the machine crq serve runs on, " + view.Host
		case f.wide && !slices.Contains(view.Fixes, f.repo): // nobody asked for it there
			q.launch = nil
		case !slices.Contains(view.Active, f.repo):
			problem = "crq does not review this repository, add it with crq repos add " + f.repo + " --autofix"
		case !slices.Contains(view.Fixes, f.repo):
			problem = "unattended fixing is off for this repository, turn it on with crq repos add " + f.repo + " --autofix"
		}
		if problem != "" {
			q.launch = nil // what it began still has to end
			if view.Host != f.host {
				q.resume = nil
			}
			q.problems = append(q.problems, fixResult{Repo: f.repo, Problem: problem})
		}
		queues[i] = q
	}
	return queues
}

// tell writes down why pull requests are left alone, if that changed.
func (fleet *fixerFleet) tell(view snapshot, batch fixBatch) error {
	if fleet.status.File == "" {
		return nil
	}
	left := map[string]string{}
	for _, d := range view.Jobs {
		if why := fleet.unclaimed[d.Pull.Key()]; why != "" && d.Action == "fix" {
			left[d.Pull.Key()] = why
		}
	}
	for _, r := range slices.Concat(batch.excluded, batch.problems) {
		key := r.Repo
		if r.PR != 0 {
			key = v3.Key(r.Repo, r.PR)
		}
		left[key] = r.Problem
	}
	if maps.Equal(left, fleet.status.Left) {
		return nil
	}
	next := fleet.status
	next.Left = left
	if err := next.write(fleet.dir); err != nil {
		return err
	}
	fleet.status.Left = left
	return nil
}

type fixBatch struct {
	jobs               []v3.Decision
	problems, excluded []fixResult
}

// Advance after each pick, including across scans. Resuming a receipt
// needs a local worker, but does not spend a second provider slot.
func (fleet *fixerFleet) selectJobs(view snapshot, active map[string]bool) fixBatch {
	queues := fleet.candidates(view, active)
	var batch fixBatch
	slots := fleet.concurrency - len(active)
	spare := slots
	for _, q := range queues {
		spare -= q.occupied
		batch.problems = append(batch.problems, q.problems...)
		batch.excluded = append(batch.excluded, q.excluded...)
	}
	for len(batch.jobs) < slots {
		picked := false
		for range queues {
			q := &queues[fleet.cursor]
			fleet.cursor = (fleet.cursor + 1) % len(queues)
			switch {
			case len(q.resume) > 0:
				batch.jobs = append(batch.jobs, q.resume[0])
				q.resume = q.resume[1:]
			case spare > 0 && len(q.launch) > 0:
				batch.jobs = append(batch.jobs, q.launch[0])
				q.launch = q.launch[1:]
				spare--
			default:
				continue
			}
			picked = true
			break
		}
		if !picked {
			break
		}
	}
	return batch
}

// Both entry points hold the same per-repo locks for the entire run.
// Acquire every named repository before reading the queue or claiming work.
func (fleet *fixerFleet) run(ctx context.Context, out io.Writer) error {
	if _, err := autofix.Local(fleet.dir, 1); err != nil {
		return err
	}
	owners := make(map[string]fixer, len(fleet.repos))
	for _, f := range fleet.repos {
		lock, err := lockFixer(f.lockPath())
		if err != nil {
			return fmt.Errorf("%s: %w", f.repo, err)
		}
		defer lock.Close()
		owners[f.repo] = f
	}
	if fleet.status.File != "" {
		// One file per machine says what may be chosen there.
		lock, err := lockFixer(fleetLock(fleet.dir))
		if err != nil {
			return fmt.Errorf("crq fixer --fleet: %w", errors.Join(err, errors.New("put all repositories in one file")))
		}
		defer lock.Close()
		fleet.status.Since = time.Now().UTC()
		if err := fleet.status.write(fleet.dir); err != nil {
			return err
		}
	}
	untidy := true // at the start, and after every fix
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	active := map[string]bool{}
	results := make(chan fixResult, fleet.concurrency)
	last := map[string]fixResult{}
	fleet.inputMismatch, fleet.unclaimed = make(map[string]fixResult), map[string]string{}
	var failed error
	report := func(r fixResult) error {
		key := v3.Key(r.Repo, r.PR)
		if last[key] == r {
			return nil
		}
		last[key] = r
		if fleet.once && r.Problem != "" {
			if r.PR == 0 {
				key = r.Repo
			}
			if r.Receipt != 0 {
				key += fmt.Sprintf(" receipt %d", r.Receipt)
			}
			failed = errors.Join(failed, fmt.Errorf("%s: %s", key, r.Problem))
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
			view, err := fleet.overview(ctx)
			var taken []fixResult
			had := len(fleet.repos)
			for _, f := range fleet.covered(view) {
				lock, err := lockFixer(f.lockPath())
				if err != nil {
					taken = append(taken, fixResult{Repo: f.repo, Problem: err.Error()})
					continue
				}
				defer lock.Close()
				fleet.repos, owners[f.repo] = append(fleet.repos, f), f
			}
			if len(fleet.repos) > had { // somebody could begin a fix there until now
				view, err = fleet.overview(ctx)
			}
			if err != nil {
				if fleet.once {
					return err
				}
				for _, f := range fleet.entries() {
					if err := report(fixResult{Repo: f.repo, Problem: err.Error()}); err != nil {
						return err
					}
				}
				tick.Reset(fleet.interval)
				continue
			}
			batch := fleet.selectJobs(view, active)
			batch.problems = append(batch.problems, taken...)
			if err := fleet.tell(view, batch); err != nil {
				fmt.Fprintln(os.Stderr, "crq: tell the dashboard what is left alone:", err)
			}
			if untidy {
				if err := tidyFixes(ctx, fleet.dir, view.Jobs, time.Now()); err != nil {
					fmt.Fprintln(os.Stderr, "crq: tidy old fixes:", err)
				}
				untidy = false
			}
			for _, f := range fleet.entries() {
				if !slices.ContainsFunc(batch.problems, func(r fixResult) bool { return r.Repo == f.repo && r.PR == 0 }) {
					delete(last, v3.Key(f.repo, 0))
				}
			}
			for _, problem := range batch.problems {
				if err := report(problem); err != nil {
					return err
				}
			}
			for _, d := range batch.jobs {
				f := owners[d.Pull.Repo]
				active[d.Pull.Key()] = true
				workers.Go(func() {
					r := fixResult{Repo: f.repo, PR: d.Pull.PR}
					if err := f.runJob(ctx, d, &r); err != nil {
						r.Problem = err.Error()
					}
					results <- r
				})
			}
			if !fleet.once {
				tick.Reset(fleet.interval)
			} else if len(active) == 0 {
				if failed != nil {
					return failed
				}
				for _, f := range fleet.entries() {
					if err := report(fixResult{Repo: f.repo, Phase: "idle"}); err != nil {
						return err
					}
				}
				return nil
			}
		case r := <-results:
			delete(active, v3.Key(r.Repo, r.PR))
			if delete(fleet.unclaimed, v3.Key(r.Repo, r.PR)); r.Receipt == 0 && r.Problem != "" {
				fleet.unclaimed[v3.Key(r.Repo, r.PR)] = r.Problem
			}
			untidy = true
			if r.skippedHead != "" {
				// Subsequent diagnostics may replace the displayed message.
				// They do not change the inputs already checked for this PR.
				fleet.inputMismatch[v3.Key(r.Repo, r.PR)] = r
			}
			if err := report(r); err != nil {
				return err
			}
			if fleet.once && len(active) == 0 {
				return failed
			}
		}
	}
}

func (f fixer) runJob(ctx context.Context, d v3.Decision, r *fixResult) error {
	if f.propagate && (d.StackPlan != nil || d.Work != nil && !d.Work.Acknowledged && d.Work.Runner == "stack") {
		return f.updateStack(ctx, d, r)
	}
	if err := f.beforeClaim(ctx, d); err != nil {
		return err
	}
	return f.process(ctx, d, r)
}
