package main

import (
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func parseRule(args []string) (v3.Rule, error) {
	var r v3.Rule
	if len(args) < 2 {
		return r, errors.New("usage: crq-v3 rule set ID REPO [--prs 12,14] [--require codex,greptile] [--skip coderabbit]")
	}
	r.ID = args[0]
	if args[1] != "*" {
		r.Scope.Repo = strings.ToLower(args[1])
		if !v3.ValidRepo(r.Scope.Repo) {
			return r, errors.New("expected owner/repo or *")
		}
	}
	fs := flag.NewFlagSet("crq-v3 rule set ID REPO", flag.ContinueOnError)
	prs := fs.String("prs", "", "comma-separated pull request numbers")
	fs.StringVar(&r.Scope.Stack, "stack", "", "GitHub stack number")
	fs.StringVar(&r.Scope.Label, "label", "", "label name")
	fs.StringVar(&r.Scope.Author, "author", "", "GitHub login")
	fs.StringVar(&r.Scope.Branch, "branch", "", "head branch glob")
	deadline := fs.Duration("deadline", 0, "round deadline, e.g. 10m or 0s to clear")
	expires := fs.String("expires", "", "expiration timestamp (RFC3339)")
	cap := fs.Int64("budget-cents", 0, "total estimated cost allowed for this rule")
	stage := fs.Int("stage", 0, "wait for required reviewers at lower stages")
	require := fs.String("require", "", "required reviewers, comma-separated")
	must := fs.String("must-answer", "", "required reviewers that block on timeout")
	optional := fs.String("optional", "", "optional reviewers")
	skip := fs.String("skip", "", "disable reviewers")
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
		case "deadline":
			d := v3.Duration(*deadline)
			r.Deadline = &d
		case "budget-cents":
			r.BudgetCents = cap
		}
	})
	if invalid != nil {
		return r, invalid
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
	return r, nil
}
