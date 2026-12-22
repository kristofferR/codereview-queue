package writer

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/shadow"
)

type cutoverObserver interface {
	github.DiscoveryClient
	github.Observer
}

type cutoverScan struct {
	client cutoverObserver
	host   map[string]fixerHostRepo
}

type cutoverPreview struct {
	Reports []shadow.Report `json:"reports"`
	Offers  []v3.Request    `json:"command_offers"`
	Fixes   []fixScreen     `json:"fix_checks"`
}

// These are independent checks, never a grant or a prediction of a push.
// In particular, an unscoped validator cannot advertise file coverage.
type fixScreen struct {
	v3.Target
	Findings         int    `json:"findings"`
	AutomaticBlocked bool   `json:"automatic_blocked"`
	CodexProblem     string `json:"codex_problem,omitempty"`
	Runner           string `json:"runner,omitempty"`
	HostProblems     int    `json:"host_problems,omitempty"`
	ExcludedPR       bool   `json:"excluded_pr,omitempty"`
	ValidatorSHA256  string `json:"validator_sha256,omitempty"`
	InScope          *int   `json:"in_scope,omitempty"`
}

func parseFixerReport(data []byte) (map[string]fixerHostRepo, error) {
	var report fixerHostReport
	if v3.Decode(data, &report) != nil || report.Host == "" || report.Concurrency < 1 || report.Concurrency > 4 || len(report.Repos) == 0 {
		return nil, errors.New("expected a complete fixer --check-host report")
	}
	host := make(map[string]fixerHostRepo, len(report.Repos))
	passed := true
	for _, r := range report.Repos {
		if !v3.ValidRepo(r.Repo) || host[r.Repo].Repo != "" || !v3.AutomatedRunner(r.Runner) {
			return nil, errors.New("expected a unique repository and runner in fixer report")
		}
		if r.PRs != nil && (len(r.PRs) == 0 || r.PRs[0] <= 0 || !slices.IsSorted(r.PRs) || len(slices.Compact(r.PRs)) != len(r.PRs)) {
			return nil, errors.New("expected a sorted list of unique positive PR numbers in fixer report")
		}
		digest, err := hex.DecodeString(r.ValidatorSHA256)
		if err != nil || r.Publish && len(digest) != 32 || !r.Publish && (r.Coverage != nil || len(digest) != 0) {
			return nil, errors.New("inconsistent validator in fixer report")
		}
		passed = passed && len(r.Problems) == 0
		host[r.Repo] = r
	}
	if passed != report.Passed {
		return nil, errors.New("inconsistent host checks in fixer report")
	}
	return host, nil
}

func (scan cutoverScan) screenFix(s *v3.State, d v3.Decision) fixScreen {
	row := fixScreen{Target: d.Pull.Target, Findings: len(d.Findings), AutomaticBlocked: !eligibleFix(d)}
	if err := proposalSources(s, d); err != nil {
		row.CodexProblem = err.Error()
	}
	if r, ok := scan.host[row.Repo]; ok {
		row.Runner, row.HostProblems = r.Runner, len(r.Problems)
		row.ExcludedPR = len(r.PRs) > 0 && !slices.Contains(r.PRs, row.PR)
		row.ValidatorSHA256 = r.ValidatorSHA256
		if r.Coverage != nil {
			n := 0
			for _, f := range d.Findings {
				if r.Coverage.Allows(f.Path) {
					n++
				}
			}
			row.InScope = &n
		}
	}
	return row
}

// Forecast one discovery pass with the proposed writer's policy and inherited
// state. This path has neither a journal nor a dispatch client.
func (scan cutoverScan) preview(ctx context.Context, original crq.State, seed v3.Import, at time.Time, cfg crq.Config) (*cutoverPreview, error) {
	client := scan.client
	s := v3.New()
	if _, err := s.Apply(v3.Event{Version: v3.JournalVersion, At: at, Import: &seed}); err != nil {
		return nil, err
	}

	const maxOpen = 120 // one default hourly poll budget
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var open []v3.Target
	start := time.Now().UTC()
	listings, err := github.Discover(ctx, client, seed.Repos, func(repo string, pr int) {
		open = append(open, v3.Target{Repo: repo, PR: pr})
		if len(open) > maxOpen {
			cancel()
		}
	})
	if len(open) > maxOpen {
		return nil, fmt.Errorf("cutover check --observe supports at most %d open PRs, use a smaller scope", maxOpen)
	}
	if err != nil {
		for _, repo := range seed.Repos {
			if issue := intake.ReadProblem(listings[repo].Err); issue != "" {
				return nil, fmt.Errorf("discover open PRs for %s: %s", repo, issue)
			}
		}
		return nil, fmt.Errorf("discover open PRs: %s", intake.ReadProblem(err))
	}
	scans := make(map[string]intake.Coverage, len(seed.Repos))
	for _, repo := range seed.Repos {
		listing, ok := listings[repo]
		if !ok || listing.Archived || listing.RenamedTo != "" || listing.Err != nil {
			return nil, fmt.Errorf("need a complete open PR listing for %s under its current name", repo)
		}
		scans[repo] = intake.Coverage{ScannedAt: start, CompleteAt: time.Now().UTC(), Open: listing.Open}
	}

	opts := github.ObservationOptions{Skip: cfg.ReviewExclusion, SummaryTiming: s.SummaryTiming}
	for _, target := range open {
		started := time.Now().UTC()
		pull, reviews, err := github.ObserveWith(ctx, client, s.Policy, target.Repo, target.PR, started, opts)
		if err != nil {
			return nil, fmt.Errorf("observe %s: %s", target.Key(), intake.ReadProblem(err))
		}
		if pull.Closed || pull.Key() != target.Key() {
			return nil, fmt.Errorf("open PR listing changed for %s, repeat the check", target.Key())
		}
		event, _ := s.Observation(pull, reviews)
		event.ReadStartedAt, event.At = started, time.Now().UTC()
		if data, err := json.Marshal(event); err != nil || len(data) > v3.MaxRecordSize {
			return nil, fmt.Errorf("observation for %s exceeds the writer record limit", target.Key())
		}
		if _, err := s.Apply(event); err != nil {
			return nil, fmt.Errorf("preview %s: %w", target.Key(), err)
		}
		scan := scans[target.Repo]
		scan.ObservedAt = event.At
		scans[target.Repo] = scan
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	view := shadow.Snapshot{Now: now, Policy: s.Policy, PolicyRevision: s.PolicyRevision, Sequence: s.Seq,
		Jobs: s.Decisions(now), Intake: &intake.Status{Repositories: scans}}
	result := cutoverPreview{Offers: []v3.Request{}, Fixes: []fixScreen{}}
	for _, d := range view.Jobs {
		if d.Action == "fix" {
			result.Fixes = append(result.Fixes, scan.screenFix(s, d))
		}
	}
	for _, repo := range seed.Repos {
		report, err := shadow.Compare(&original, view, repo)
		if err != nil {
			return nil, err
		}
		result.Reports = append(result.Reports, report)
	}
	// Only expose targets. A real command still requires a fresh read and
	// reservation, including the live account slot for a shared primary.
	for _, reviewer := range slices.Sorted(maps.Keys(s.Policy.Reviewers)) {
		if command := s.NextCommand(reviewer, now); command != nil {
			result.Offers = append(result.Offers, command.Request)
		}
	}
	return &result, nil
}
