package writer

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func parseRule(args []string) (v3.Rule, error) {
	var r v3.Rule
	if len(args) < 2 {
		return r, errors.New("usage: crq rule set ID REPO [--prs 12,14] [--require codex,greptile] [--skip coderabbit]")
	}
	r.ID = args[0]
	if args[1] != "*" {
		r.Scope.Repo = strings.ToLower(args[1])
		if !v3.ValidRepo(r.Scope.Repo) {
			return r, errors.New("expected owner/repo or *")
		}
	}
	fs := flag.NewFlagSet("crq rule set ID REPO", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	prs := fs.String("prs", "", "comma-separated pull request numbers")
	fs.StringVar(&r.Scope.Stack, "stack", "", "GitHub stack number")
	fs.StringVar(&r.Scope.Label, "label", "", "label name")
	fs.StringVar(&r.Scope.Author, "author", "", "GitHub login")
	fs.StringVar(&r.Scope.Branch, "branch", "", "head branch glob")
	deadline := fs.String("deadline", "", "review window, e.g. 10m or none")
	fs.StringVar(&r.DeadlineFor, "deadline-for", "", "apply the deadline to one reviewer")
	onTimeout := fs.String("on-timeout", "", "skip or halt when a required answer is missing")
	expires := fs.String("expires", "", "expiration timestamp (RFC3339)")
	cap := fs.Int64("budget-cents", 0, "total estimated cost allowed for this rule")
	rounds := fs.Int("max-review-rounds", 0, "distinct reviewed heads per PR, zero disables the limit")
	onePass := fs.Bool("one-pass", false, "skip confirmation after settling the last finding")
	stage := fs.Int("stage", 0, "wait for required reviewers at lower stages")
	require := fs.String("require", "", "required reviewers, comma-separated")
	must := fs.String("must-answer", "", "required reviewers that block on timeout")
	optional := fs.String("optional", "", "optional reviewers")
	once := fs.String("once", "", "review once per PR, for reviewers enabled by this rule")
	block := fs.String("block-when-out", "", "keep waiting for them while their account is out")
	skip := fs.String("skip", "", "disable reviewers")
	fs.BoolVar(&r.Only, "only", false, "drop every reviewer this rule does not name")
	check := fs.String("suggest-check", "", "advisory CI check, app-slug:check name")
	paths := fs.String("paths", "", "comma-separated files or directory prefixes for --suggest-check")
	if err := fs.Parse(args[2:]); err != nil {
		return r, err
	}
	if fs.NArg() > 0 {
		return r, fmt.Errorf("unexpected rule argument %q", fs.Arg(0))
	}
	var invalid error
	fs.Visit(func(f *flag.Flag) {
		if strings.TrimSpace(f.Value.String()) == "" {
			invalid = fmt.Errorf("empty --%s", f.Name)
		}
		switch f.Name {
		case "stage":
			if *stage < 0 || *require == "" && *must == "" && *optional == "" {
				invalid = errors.New("--stage needs a non-negative stage and an enabled reviewer")
			}
		case "budget-cents":
			r.BudgetCents = cap
		case "max-review-rounds":
			r.MaxReviewRounds = rounds
		case "one-pass":
			r.OnePass = onePass
		}
	})
	if invalid != nil {
		return r, invalid
	}
	if *deadline != "" {
		var d v3.Duration
		if *deadline != "none" {
			window, err := time.ParseDuration(*deadline)
			if err != nil || window < 0 {
				return r, errors.New("--deadline needs a non-negative duration or none")
			}
			d = v3.Duration(window)
		}
		r.Deadline = &d
	}
	r.OnTimeout = v3.TimeoutAction(*onTimeout)
	if r.DeadlineFor != "" && r.Deadline == nil {
		return r, errors.New("--deadline-for needs --deadline")
	}
	if r.OnTimeout != "" && (r.Deadline == nil || *r.Deadline == 0 || r.OnTimeout != v3.TimeoutSkip && r.OnTimeout != v3.TimeoutHalt) {
		return r, errors.New("--on-timeout needs skip or halt and a positive --deadline")
	}
	if *check != "" || *paths != "" {
		app, name, ok := strings.Cut(*check, ":")
		if !ok || *paths == "" {
			return r, errors.New("use --suggest-check 'app-slug:check name' with --paths file,directory/")
		}
		r.SuggestChecks = []v3.CheckSuggestion{{
			CheckRef: v3.CheckRef{AppSlug: app, Name: name}, Paths: strings.Split(*paths, ","),
		}}
	}
	if *expires != "" {
		at, err := time.Parse(time.RFC3339, *expires)
		if err != nil {
			return r, err
		}
		r.Expires = &at
	}
	if *prs != "" {
		for _, n := range strings.Split(*prs, ",") {
			pr, err := strconv.Atoi(strings.TrimSpace(n))
			if err != nil || pr <= 0 {
				return r, fmt.Errorf("invalid PR %q", n)
			}
			r.Scope.PRs = append(r.Scope.PRs, pr)
		}
	}
	r.Reviewers = map[string]v3.Selection{}
	for _, group := range []struct {
		names     string
		selection v3.Selection
	}{
		{*require, v3.Selection{Mode: "required", Stage: *stage}},
		{*must, v3.Selection{Mode: "required", Stage: *stage, MustAnswer: true}},
		{*optional, v3.Selection{Mode: "optional", Stage: *stage}},
		{*skip, v3.Selection{Mode: "off"}},
	} {
		if group.names == "" {
			continue
		}
		for _, name := range strings.Split(group.names, ",") {
			name = strings.TrimSpace(name)
			if _, exists := r.Reviewers[name]; exists || name == "" {
				return r, fmt.Errorf("empty or duplicate reviewer %q", name)
			}
			r.Reviewers[name] = group.selection
		}
	}
	for _, group := range []struct {
		flag, names string
		optional    bool // it also means something for an optional reviewer
		set         func(*v3.Selection)
	}{
		{"--once", *once, true, func(sel *v3.Selection) { sel.Once = true }},
		{"--block-when-out", *block, false, func(sel *v3.Selection) { sel.IfOut = "block" }},
	} {
		if group.names == "" {
			continue
		}
		for _, name := range strings.Split(group.names, ",") {
			name = strings.TrimSpace(name)
			sel, ok := r.Reviewers[name]
			if !ok || sel.Mode != "required" && (sel.Mode != "optional" || !group.optional) {
				return r, fmt.Errorf("%s does not fit how this rule selects %q", group.flag, name)
			}
			group.set(&sel)
			r.Reviewers[name] = sel
		}
	}
	return r, nil
}

// Scope is the known backlog, including jobs a narrower replacement drops.
// This read never activates a rule or schedules a GitHub observation.
type rulePreview struct {
	PolicyRevision uint64      `json:"policy_revision"`
	Rule           v3.Rule     `json:"rule"`
	Open           []v3.Target `json:"open"`
	Removed        []v3.Target `json:"removed,omitempty"`
	ActiveHolds    []string    `json:"active_holds,omitempty"`
	DormantHolds   []string    `json:"dormant_holds,omitempty"`
	Unknown        []int       `json:"unknown_prs,omitempty"`
}

func previewRule(s *v3.State, now time.Time, rule v3.Rule) (rulePreview, error) {
	result := rulePreview{PolicyRevision: s.PolicyRevision, Rule: rule, Open: []v3.Target{}}
	e := v3.Event{At: now, Version: v3.JournalVersion, RuleEdit: &v3.RuleEdit{ID: rule.ID, Set: &rule}}
	if err := s.Check(e); err != nil {
		return result, err
	}
	var old v3.Rule
	for _, prev := range s.Policy.Rules {
		if prev.ID == rule.ID {
			old = prev
			break
		}
	}
	for _, key := range s.Keys() {
		j := s.Jobs[key]
		p := j.Pull
		if !rule.Matches(p, now) {
			if old.ID != "" && !p.Closed && old.Matches(p, now) {
				result.Removed = append(result.Removed, p.Target)
			}
			continue
		}
		if !p.Closed {
			result.Open = append(result.Open, p.Target)
		}
		if j.Hold != "" {
			if p.Closed {
				result.DormantHolds = append(result.DormantHolds, key)
			} else {
				result.ActiveHolds = append(result.ActiveHolds, key)
			}
		}
	}
	for _, pr := range rule.Scope.PRs {
		if s.Jobs[v3.Key(rule.Scope.Repo, pr)] == nil {
			result.Unknown = append(result.Unknown, pr)
		}
	}
	return result, nil
}
