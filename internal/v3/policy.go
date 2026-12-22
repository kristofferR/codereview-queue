// Package v3 is the deterministic review engine. It has no clock, transport,
// persistence or vendor-specific decision paths. Live jobs and replay feed it
// the same ordered events.
package v3

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Duration uses Go's duration syntax on the wire. An explicit "0s" clears
// an inherited deadline. An omitted deadline inherits it.
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	t, err := time.ParseDuration(s)
	if err != nil || t < 0 {
		return fmt.Errorf("invalid non-negative duration %q", s)
	}
	*d = Duration(t)
	return nil
}

// Reviewer describes a source of evidence. Commands are proposals for a
// worker, never shell commands executed by the engine.
type Reviewer struct {
	Login         string   `json:"login,omitempty"`
	AppSlug       string   `json:"app_slug,omitempty"`
	CheckName     string   `json:"check_name,omitempty"`
	CleanReviews  []string `json:"clean_reviews,omitempty"`
	Command       string   `json:"command,omitempty"`
	Model         string   `json:"model,omitempty"`
	Effort        string   `json:"effort,omitempty"`
	Slots         int      `json:"slots,omitempty"`
	Interval      Duration `json:"interval,omitempty"`
	EstimateCents *int64   `json:"estimate_cents,omitempty"`
	// Lease is how long a request holds a slot without an answer. A native
	// journal gives a limited reviewer an hour when it is zero.
	Lease Duration `json:"lease,omitempty"`
	// SelfStart is how long to let the reviewer begin by itself before it
	// is asked. Zero asks at once.
	SelfStart Duration     `json:"self_start,omitempty"`
	OSS       *Eligibility `json:"oss,omitempty"`
	Cleanup   string       `json:"cleanup,omitempty"`
}

type Eligibility struct {
	Stars        int      `json:"stars,omitempty"`
	Licenses     []string `json:"licenses,omitempty"`
	Approval     bool     `json:"approval,omitempty"`
	PushedWithin Duration `json:"pushed_within,omitempty"`
}

type Scope struct {
	Repo   string `json:"repo,omitempty"`
	PRs    []int  `json:"prs,omitempty"`
	Stack  string `json:"stack,omitempty"`
	Label  string `json:"label,omitempty"`
	Branch string `json:"branch,omitempty"`
	Author string `json:"author,omitempty"`
}

// An omitted selector means "any". Reject explicit empty selectors and
// duplicated keys, which could turn a narrow agent instruction into a
// fleet-wide change. An explicit {} is the fleet scope.
func (s *Scope) UnmarshalJSON(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return fmt.Errorf("expected scope object")
	}
	var result Scope
	fields := map[string]*string{
		"repo": &result.Repo, "stack": &result.Stack, "author": &result.Author,
		"branch": &result.Branch, "label": &result.Label,
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return err
		}
		if key == "prs" && result.PRs == nil {
			if err := d.Decode(&result.PRs); err != nil || len(result.PRs) == 0 {
				return fmt.Errorf("prs needs a non-empty list of PR numbers")
			}
			continue
		}
		name, _ := key.(string)
		field := fields[name]
		if field == nil || *field != "" {
			return fmt.Errorf("unknown or repeated scope selector %q", name)
		}
		if err := d.Decode(field); err != nil || strings.TrimSpace(*field) == "" {
			return fmt.Errorf("empty or invalid scope selector %q", name)
		}
	}
	*s = result
	return nil
}

type Selection struct {
	Mode       string `json:"mode"` // required, optional or off
	Stage      int    `json:"stage,omitempty"`
	MustAnswer bool   `json:"must_answer,omitempty"`
	Once       bool   `json:"once,omitempty"`
	// IfOut "block" keeps waiting for this reviewer while its account is
	// out. By default the round continues without it.
	IfOut string `json:"if_out,omitempty"`
}

type CheckRef struct {
	AppSlug string `json:"app_slug"`
	Name    string `json:"name"`
}

type TimeoutAction string

const (
	TimeoutHalt TimeoutAction = "halt"
	TimeoutSkip TimeoutAction = "skip"
)

type Rule struct {
	ID        string               `json:"id"`
	Scope     Scope                `json:"scope"`
	Expires   *time.Time           `json:"expires,omitempty"`
	Reviewers map[string]Selection `json:"reviewers,omitempty"`
	// Only drops every reviewer a wider rule chose and this one does not.
	Only            bool              `json:"only,omitempty"`
	Deadline        *Duration         `json:"deadline,omitempty"`
	DeadlineFor     string            `json:"deadline_for,omitempty"`
	OnTimeout       TimeoutAction     `json:"on_timeout,omitempty"`
	BudgetCents     *int64            `json:"budget_cents,omitempty"`
	MaxReviewRounds *int              `json:"max_review_rounds,omitempty"`
	OnePass         *bool             `json:"one_pass,omitempty"`
	RetryChecks     []CheckRef        `json:"retry_checks,omitempty"`
	SuggestChecks   []CheckSuggestion `json:"suggest_checks,omitempty"`
}

func (r *Rule) UnmarshalJSON(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return fmt.Errorf("expected rule object")
	}
	var seen []string
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return err
		}
		name, _ := key.(string)
		if slices.ContainsFunc(seen, func(prior string) bool { return strings.EqualFold(prior, name) }) {
			return fmt.Errorf("repeated rule field %q", name)
		}
		seen = append(seen, name)
		if err := d.Decode(new(json.RawMessage)); err != nil {
			return err
		}
	}
	type wire Rule
	if err := Decode(data, (*wire)(r)); err != nil {
		return err
	}
	for _, name := range seen {
		if strings.EqualFold(name, "deadline_for") && r.DeadlineFor == "" ||
			strings.EqualFold(name, "on_timeout") && r.OnTimeout == "" {
			return fmt.Errorf("empty rule field %q", name)
		}
	}
	return nil
}

type Policy struct {
	Reviewers map[string]Reviewer `json:"reviewers"`
	Rules     []Rule              `json:"rules"`
}

// WithCatalog retains the definitions behind old evidence even if a rule
// no longer selects them. Rules themselves are replaced as one ordered set.
func (p Policy) WithCatalog(known map[string]Reviewer) Policy {
	all := make(map[string]Reviewer, len(known)+len(p.Reviewers))
	maps.Copy(all, known)
	maps.Copy(all, p.Reviewers)
	p.Reviewers = all
	return p
}

var (
	nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,79}$`)
	repoRE = regexp.MustCompile(`^[a-z0-9-]+/[a-z0-9_.-]+$`)
)

// ValidName reports whether s can name a reviewer, a rule or a machine.
func ValidName(s string) bool { return nameRE.MatchString(s) }

func ValidRepo(repo string) bool {
	return repoRE.MatchString(repo) && !strings.HasSuffix(repo, "/.") && !strings.HasSuffix(repo, "/..")
}

func (p Policy) Validate() error {
	logins := map[string]string{}
	checks := map[[2]string]string{}
	for name, r := range p.Reviewers {
		if !nameRE.MatchString(name) || r.Slots < 0 || r.Interval < 0 || r.Lease < 0 || r.SelfStart < 0 ||
			r.EstimateCents != nil && *r.EstimateCents < 0 || r.OSS != nil && (r.OSS.Stars < 0 || r.OSS.PushedWithin < 0) {
			return fmt.Errorf("invalid reviewer %q", name)
		}
		if r.Login == "" && r.Model == "" {
			return fmt.Errorf("reviewer %q needs a GitHub login or worker model", name)
		}
		if (r.AppSlug == "") != (r.CheckName == "") || r.AppSlug != "" && r.Login == "" {
			return fmt.Errorf("reviewer %q needs both an app slug and a check name for GitHub checks", name)
		}
		samples := map[string]bool{}
		for _, body := range r.CleanReviews {
			if !strings.HasSuffix(strings.ToLower(r.Login), "[bot]") || strings.TrimSpace(body) == "" || samples[body] {
				return fmt.Errorf("reviewer %q needs a bot login and distinct, non-empty clean review samples", name)
			}
			samples[body] = true
		}
		if r.AppSlug != "" {
			key := [2]string{r.AppSlug, r.CheckName}
			if other, ok := checks[key]; ok {
				return fmt.Errorf("reviewers %q and %q share a check", other, name)
			}
			checks[key] = name
		}
		if r.Login != "" {
			login := strings.ToLower(r.Login)
			if other, ok := logins[login]; ok {
				return fmt.Errorf("reviewers %q and %q share login %q", other, name, login)
			}
			logins[login] = name
		}
		switch r.Cleanup {
		case "", "keep", "minimize", "delete":
		default:
			return fmt.Errorf("invalid cleanup policy for %q", name)
		}
	}
	ids := map[string]bool{}
	for _, rule := range p.Rules {
		if !nameRE.MatchString(rule.ID) || ids[rule.ID] {
			return fmt.Errorf("invalid or duplicate rule %q", rule.ID)
		}
		ids[rule.ID] = true
		if err := rule.validate(p.Reviewers); err != nil {
			return fmt.Errorf("rule %s: %w", rule.ID, err)
		}
	}
	return nil
}

func (r Rule) checkVersion(version uint8) error {
	if version < 21 && r.Only {
		return fmt.Errorf("a complete reviewer list requires journal version 21 or later")
	}
	if version < 14 && len(r.SuggestChecks) > 0 {
		return fmt.Errorf("check suggestions require journal version 14 or later")
	}
	if version < 16 && (r.OnTimeout != "" || r.DeadlineFor != "") {
		return fmt.Errorf("timeout actions and reviewer deadlines require journal version 16 or later")
	}
	for _, sel := range r.Reviewers {
		if version < 19 && sel.IfOut != "" {
			return fmt.Errorf("account outage settings require journal version 19 or later")
		}
	}
	return nil
}

func (r Rule) validate(known map[string]Reviewer) error {
	s := r.Scope
	if s.PRs != nil && len(s.PRs) == 0 {
		return fmt.Errorf("empty PR group")
	}
	if s.Repo != "" && !ValidRepo(s.Repo) || s.Repo == "" && (len(s.PRs) > 0 || s.Stack != "") {
		return fmt.Errorf("use a lowercase owner/repo for a repository, PR group or stack")
	}
	if _, err := path.Match(s.Branch, ""); err != nil {
		return fmt.Errorf("invalid branch pattern %q", s.Branch)
	}
	for _, n := range s.PRs {
		if n < 1 {
			return fmt.Errorf("invalid PR %d", n)
		}
	}
	if r.DeadlineFor != "" {
		if _, ok := known[r.DeadlineFor]; !ok || r.Deadline == nil {
			return fmt.Errorf("deadline_for needs a known reviewer and an explicit deadline")
		}
	}
	if r.OnTimeout != "" && (r.Deadline == nil || *r.Deadline <= 0 || r.OnTimeout != TimeoutHalt && r.OnTimeout != TimeoutSkip) {
		return fmt.Errorf("on_timeout needs skip or halt and a positive deadline")
	}
	for _, check := range r.RetryChecks {
		if s.Repo == "" || !nameRE.MatchString(check.AppSlug) || strings.TrimSpace(check.Name) == "" {
			return fmt.Errorf("check retry suggestions need a repository, app slug and check name")
		}
	}
	for _, check := range r.SuggestChecks {
		if s.Repo == "" || !nameRE.MatchString(check.AppSlug) || strings.TrimSpace(check.Name) == "" || len(check.Paths) == 0 {
			return fmt.Errorf("check suggestions need a repository, app slug, check name and paths")
		}
		for _, pattern := range check.Paths {
			if !validCheckPath(pattern) {
				return fmt.Errorf("expected a literal repository file or directory prefix, got %q", pattern)
			}
		}
	}
	if r.Only && len(r.Reviewers) == 0 {
		return fmt.Errorf("a complete reviewer list needs at least one reviewer")
	}
	if len(r.Reviewers) == 0 && r.Deadline == nil && r.BudgetCents == nil && r.MaxReviewRounds == nil && len(r.RetryChecks) == 0 && len(r.SuggestChecks) == 0 && r.OnePass == nil {
		return fmt.Errorf("empty rule")
	}
	if r.Deadline != nil && *r.Deadline < 0 || r.BudgetCents != nil && *r.BudgetCents < 0 || r.MaxReviewRounds != nil && *r.MaxReviewRounds < 0 {
		return fmt.Errorf("negative deadline or budget")
	}
	for name, sel := range r.Reviewers {
		if _, ok := known[name]; !ok {
			return fmt.Errorf("unknown reviewer %q", name)
		}
		if sel.Mode != "required" && sel.Mode != "optional" && sel.Mode != "off" ||
			sel.Stage < 0 || sel.MustAnswer && sel.Mode != "required" || sel.Mode == "off" && (sel.Stage != 0 || sel.Once || sel.IfOut != "") ||
			sel.IfOut != "" && sel.IfOut != "block" {
			return fmt.Errorf("invalid selection for %q", name)
		}
	}
	return nil
}

// Matches is shared by scope previews and the live policy resolver.
func (r Rule) Matches(p Pull, now time.Time) bool {
	if r.Expires != nil && !now.Before(*r.Expires) {
		return false
	}
	s := r.Scope
	if s.Repo != "" && s.Repo != p.Repo || len(s.PRs) > 0 && !slices.Contains(s.PRs, p.PR) ||
		s.Stack != "" && s.Stack != p.Stack || s.Author != "" && !strings.EqualFold(s.Author, p.Author) ||
		s.Label != "" && !slices.ContainsFunc(p.Labels, func(l string) bool { return strings.EqualFold(l, s.Label) }) {
		return false
	}
	if s.Branch != "" {
		ok, _ := path.Match(s.Branch, p.Branch)
		return ok
	}
	return true
}

type reviewWindow struct {
	duration Duration
	action   TimeoutAction
	rule     string
}

func (w reviewWindow) mustAnswer(sel Selection) bool {
	if w.action == "" {
		return sel.MustAnswer
	}
	return sel.Mode == "required" && w.action == TimeoutHalt
}

type effective struct {
	matched           []string
	expires           *time.Time
	window            reviewWindow
	windows           map[string]reviewWindow
	onePass           bool
	maxReviewRounds   *int
	reviewers         map[string]Selection
	firstReviewerRule string
	reviewerOverrides map[string]string
	budgets           []Rule
	retries           map[CheckRef]string
}

func (e *effective) windowFor(name string) reviewWindow {
	if w, ok := e.windows[name]; ok {
		return w
	}
	return e.window
}

func (e *effective) reviewerRule(name string) string {
	if rule, ok := e.reviewerOverrides[name]; ok {
		return rule
	}
	return e.firstReviewerRule
}

// Order is part of the policy, so contradictory rules are inspectable.
// Later rules replace an individual selection or deadline. Budget caps
// accumulate across scopes and cannot be waived by a more specific rule.
func (p Policy) resolve(pr Pull, now time.Time) effective {
	e := effective{window: reviewWindow{duration: Duration(30 * time.Minute)}, matched: []string{}}
	for _, rule := range p.Rules {
		if !rule.Matches(pr, now) {
			continue
		}
		e.matched = append(e.matched, rule.ID)
		if rule.Expires != nil && (e.expires == nil || rule.Expires.Before(*e.expires)) {
			e.expires = rule.Expires
		}
		if rule.Deadline != nil {
			w := reviewWindow{duration: *rule.Deadline, action: rule.OnTimeout, rule: rule.ID}
			if rule.DeadlineFor == "" {
				e.window, e.windows = w, nil
			} else {
				if e.windows == nil {
					e.windows = make(map[string]reviewWindow)
				}
				e.windows[rule.DeadlineFor] = w
			}
		}
		if rule.OnePass != nil {
			e.onePass = *rule.OnePass
		}
		if rule.MaxReviewRounds != nil {
			e.maxReviewRounds = rule.MaxReviewRounds
		}
		if rule.BudgetCents != nil {
			e.budgets = append(e.budgets, rule)
		}
		for _, check := range rule.RetryChecks {
			if e.retries == nil {
				e.retries = map[CheckRef]string{}
			}
			e.retries[check] = rule.ID
		}
		if len(rule.Reviewers) == 0 {
			continue
		}
		// A transferred repository usually has one matching reviewer rule.
		// Borrow its immutable selections until a second rule needs a merge.
		if e.reviewers == nil || rule.Only {
			e.reviewerOverrides = nil
			e.reviewers, e.firstReviewerRule = rule.Reviewers, rule.ID
			continue
		}
		if e.reviewerOverrides == nil {
			e.reviewers = maps.Clone(e.reviewers)
			e.reviewerOverrides = map[string]string{}
		}
		for name, sel := range rule.Reviewers {
			e.reviewers[name], e.reviewerOverrides[name] = sel, rule.ID
		}
	}
	return e
}

// Choice is one reviewer the rules select, and the rule that did.
type Choice struct {
	Name string `json:"name"`
	Selection
	Rule string `json:"rule"`
}

// Choices are the reviewers p selects on a pull request like this one.
func (p Policy) Choices(pull Pull, now time.Time) []Choice {
	e := p.resolve(pull, now)
	out := []Choice{}
	for _, name := range slices.Sorted(maps.Keys(e.reviewers)) {
		if sel := e.reviewers[name]; sel.Mode != "off" {
			out = append(out, Choice{name, sel, e.reviewerRule(name)})
		}
	}
	return out
}

// Window is how long a reviewer has on a pull request like this one, and what
// happens then.
func (p Policy) Window(pull Pull, now time.Time) (Duration, TimeoutAction) {
	e := p.resolve(pull, now)
	return e.window.duration, e.window.action
}

// WindowFor is the same for one reviewer, which can have its own.
func (p Policy) WindowFor(pull Pull, name string, now time.Time) (Duration, TimeoutAction) {
	e := p.resolve(pull, now)
	w := e.windowFor(name)
	return w.duration, w.action
}

// UnconfiguredOSS excludes even scoped and explicitly disabled reviewers.
// Discovery knows the repository, not which of its PRs a rule will match.
func (p Policy) UnconfiguredOSS(repo string, now time.Time) map[string]*Eligibility {
	out := make(map[string]*Eligibility)
	for name, reviewer := range p.Reviewers {
		if reviewer.OSS != nil {
			out[name] = reviewer.OSS
		}
	}
	for _, r := range p.Rules {
		if r.Scope.Repo != "" && r.Scope.Repo != repo || r.Expires != nil && !now.Before(*r.Expires) {
			continue
		}
		for name := range r.Reviewers {
			delete(out, name)
		}
	}
	return out
}

// Matches is advisory only. PR snapshots have no repository activity time.
func (e *Eligibility) Matches(p Pull, name string, pushedAt, now time.Time) bool {
	return e != nil && p.Public && p.Stars >= e.Stars &&
		(len(e.Licenses) == 0 || p.License != "" && slices.Contains(e.Licenses, p.License)) &&
		(!e.Approval || slices.Contains(p.Approved, name)) &&
		(e.PushedWithin == 0 || !pushedAt.IsZero() && !pushedAt.After(now) && now.Sub(pushedAt) <= time.Duration(e.PushedWithin))
}

// local reports a reviewer that only a worker on this machine can run.
func (r Reviewer) local() bool { return r.Model != "" && r.Login == "" && r.Command == "" }
