package writer

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/dispatch"
)

// settingsChange is one thing a person changes. One field is set.
type settingsChange struct {
	Repo           *repoPatch     `json:"repo,omitempty"`
	Reviewers      *reviewerList  `json:"reviewers,omitempty"`
	ClearReviewers string         `json:"-"` // a repository or *, for the command. A page sends an empty list
	Rule           *v3.Rule       `json:"rule,omitempty"`
	RemoveRule     string         `json:"remove_rule,omitempty"`
	Reviewer       *reviewerPatch `json:"reviewer,omitempty"`
	Filters        *v3.Filters    `json:"filters,omitempty"`
	Account        *accountChange `json:"account,omitempty"`
}

// UnmarshalJSON takes exactly one key. A second one, also the same one again,
// would be lost or mixed into the first. A null would pass for a field that
// was left out, which can mean something else.
func (c *settingsChange) UnmarshalJSON(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return errors.New("a change is an object")
	}
	keys := 0
	for ; d.More(); keys++ {
		if _, err := d.Token(); err != nil {
			return err
		}
		if err := d.Decode(new(json.RawMessage)); err != nil {
			return err
		}
	}
	if keys != 1 {
		return errors.New("a change names exactly one thing to change")
	}
	if err := noNull(data); err != nil {
		return err
	}
	type wire settingsChange
	return v3.Decode(data, (*wire)(c))
}

func noNull(data []byte) error {
	for d := json.NewDecoder(bytes.NewReader(data)); ; {
		switch token, err := d.Token(); {
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return err
		case token == nil:
			return errors.New("leave out what you do not change, null says nothing")
		}
	}
}

type settingsChanges struct {
	Changes []settingsChange `json:"changes"`
}

// repoPatch adds or removes a repository, or changes the options it names. *
// is everywhere, and owner/* every repository of an owner.
type repoPatch struct {
	Repo    string `json:"repo"`
	Removed bool   `json:"removed,omitempty"`
	Reason  string `json:"reason,omitempty"`
	v3.Options
	// Inherit gives up the repository's own value of these options. For *
	// every repository gives up its own.
	Inherit []string `json:"inherit,omitempty"`
}

func (p *repoPatch) UnmarshalJSON(data []byte) error {
	if err := noNull(data); err != nil {
		return err
	}
	type wire repoPatch
	return v3.Decode(data, (*wire)(p))
}

// reviewerList says who reviews a repository, or everywhere, and how long they
// have. It replaces what was set for that place. What it leaves out comes from
// the wider rules.
type reviewerList struct {
	Repo      string                  `json:"repo,omitempty"` // empty or * is everywhere
	Reviewers map[string]v3.Selection `json:"reviewers,omitempty"`
	// Only makes this the whole list, which it is unless it says false.
	// Otherwise it changes the list for everywhere.
	Only      *bool            `json:"only,omitempty"`
	Deadline  *v3.Duration     `json:"deadline,omitempty"`
	OnTimeout v3.TimeoutAction `json:"on_timeout,omitempty"`
	// keepDeadline leaves the deadline alone, as crq reviewers set does.
	keepDeadline bool
}

// reviewerPatch changes only the fields it names.
type reviewerPatch struct {
	Name      string       `json:"name"`
	Login     *string      `json:"login,omitempty"`
	Model     *string      `json:"model,omitempty"`
	Effort    *string      `json:"effort,omitempty"`
	Command   *string      `json:"command,omitempty"`
	Cents     *int64       `json:"cents,omitempty"`
	Slots     *int         `json:"slots,omitempty"`
	Interval  *v3.Duration `json:"interval,omitempty"`
	Lease     *v3.Duration `json:"lease,omitempty"`
	SelfStart *v3.Duration `json:"self_start,omitempty"`
	Cleanup   *string      `json:"cleanup,omitempty"`
}

func (p reviewerPatch) apply(r v3.Reviewer) v3.Reviewer {
	replace(&r.Login, p.Login)
	replace(&r.Model, p.Model)
	replace(&r.Effort, p.Effort)
	replace(&r.Command, p.Command)
	replace(&r.Slots, p.Slots)
	replace(&r.Interval, p.Interval)
	replace(&r.Lease, p.Lease)
	replace(&r.SelfStart, p.SelfStart)
	replace(&r.Cleanup, p.Cleanup)
	if p.Cents != nil {
		r.EstimateCents = p.Cents
	}
	return r
}

func replace[T any](field, value *T) {
	if value != nil {
		*field = *value
	}
}

type accountChange struct {
	Reviewer string `json:"reviewer"`
	Owner    string `json:"owner"`
	Out      bool   `json:"out"`
	Reason   string `json:"reason,omitempty"`
}

var errChanged = errors.New("somebody changed the settings meanwhile, look at them again")

// revisionOf is the revision of the settings somebody looked at, if they say.
func revisionOf(r *http.Request) *uint64 {
	if !r.URL.Query().Has("revision") {
		return nil
	}
	revision, err := strconv.ParseUint(r.URL.Query().Get("revision"), 10, 64)
	if err != nil {
		revision = ^uint64(0) // nobody has seen that one
	}
	return &revision
}

// saving is the handler for one kind of change.
func saving[T any](c *control, change func(T) settingsChange) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in T
		if decodeRequest(w, r, &in) {
			_, err := c.save(revisionOf(r), change(in))
			ack(w, err)
		}
	}
}

// changes is what a list of changes records, as one event. A revision that is
// given has to be the current one.
func (c *control) changes(s *v3.State, now time.Time, revision *uint64, changes []settingsChange) (v3.Event, error) {
	if revision != nil && *revision != s.SettingsRevision() {
		return v3.Event{}, errChanged
	}
	events, err := c.events(s, now, changes)
	if err != nil {
		return v3.Event{}, err
	}
	return together(events)
}

// save records changes together, or none of them, and applies them to
// everything already running. It returns the revision they led to.
func (c *control) save(revision *uint64, changes ...settingsChange) (uint64, error) {
	var saved uint64
	err := c.setting(func(s *v3.State, now time.Time) (v3.Event, error) {
		saved = s.SettingsRevision()
		e, err := c.changes(s, now, revision, changes)
		if err == nil {
			saved = s.Seq + 1 // nothing can come in between
		}
		return e, err
	})
	if err != nil || c.intake == nil {
		return saved, err
	}
	for _, change := range changes {
		switch {
		case change.Filters != nil:
			c.intake.Resweep()
		case change.Rule != nil:
			// A PR named by an agent may have just opened. Don't wait for the
			// next discovery sweep. The scheduler enforces its own budget.
			for _, pr := range change.Rule.Scope.PRs {
				c.intake.Hint(change.Rule.Scope.Repo, pr)
			}
		case change.Repo != nil && strings.HasSuffix(change.Repo.Repo, "/*") && !change.Repo.Removed:
			select { // look for its repositories now, not at the next round
			case c.adopt <- struct{}{}:
			default:
			}
		}
	}
	return saved, nil
}

// events is what changes record, one after the other. Each may build on the
// ones before it.
func (c *control) events(s *v3.State, now time.Time, changes []settingsChange) ([]v3.Event, error) {
	var out []v3.Event
	for i, change := range changes {
		events, err := c.changeEvents(s, now, change)
		if err != nil {
			return nil, err
		}
		out = append(out, events...)
		for _, e := range events {
			if i == len(changes)-1 {
				break // nobody looks any more
			}
			e.At = now
			if s, err = s.Try(e); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func (c *control) changeEvents(s *v3.State, now time.Time, change settingsChange) ([]v3.Event, error) {
	one := func(e v3.Event, err error) ([]v3.Event, error) {
		if errors.Is(err, errUnchanged) {
			return nil, nil
		}
		return []v3.Event{e}, err
	}
	switch {
	case change.Repo != nil:
		return c.repoEvents(s, *change.Repo)
	case change.Reviewers != nil:
		return change.Reviewers.events(s)
	case change.ClearReviewers != "":
		return one(clearReviewers(s, change.ClearReviewers))
	case change.Rule != nil:
		if v3.IsFleetRule(change.Rule.ID) {
			return nil, errors.New("fleet rules follow the fleet record, change reviewers with crq reviewers set")
		}
		return one(v3.Event{RuleEdit: &v3.RuleEdit{ID: change.Rule.ID, Set: change.Rule}}, nil)
	case change.RemoveRule != "":
		return one(v3.Event{RuleEdit: &v3.RuleEdit{ID: change.RemoveRule}}, nil)
	case change.Reviewer != nil:
		in := *change.Reviewer
		next := in.apply(s.Policy.Reviewers[in.Name])
		if next.Command != "" && !dispatch.SupportsCommand(next) {
			return nil, fmt.Errorf("crq knows no such request for %s, and would never send it", in.Name)
		}
		return one(v3.Event{ReviewerEdit: &v3.ReviewerEdit{Name: in.Name, Set: next}}, nil)
	case change.Filters != nil:
		return one(v3.Event{Filters: change.Filters}, nil)
	case change.Account != nil:
		return one(change.Account.event(s, now))
	}
	return nil, errors.New("a change names exactly one thing to change")
}

func (c *control) repoEvents(s *v3.State, in repoPatch) ([]v3.Event, error) {
	for _, name := range in.Inherit {
		if !slices.Contains(v3.OptionNames, name) && (name != v3.SameOptions || len(in.Inherit) > 1) {
			return nil, fmt.Errorf("inherit names options, %s, or only %s", strings.Join(v3.OptionNames, ", "), v3.SameOptions)
		}
	}
	record, known := s.RepoRecord(in.Repo)
	if in.Inherit != nil {
		if len(in.Inherit) == 0 {
			return nil, errors.New("inherit names the options to give up")
		}
		if in.Removed || in.Options != (v3.Options{}) {
			return nil, errors.New("change an option first, and then let it be inherited")
		}
		repos := []string{in.Repo}
		if in.Repo == v3.Everywhere {
			repos = nil
			for _, r := range s.Owners() { // first, as their repositories follow them
				repos = append(repos, r.Repo)
			}
			for _, r := range s.Repos() {
				repos = append(repos, r.Repo)
			}
		} else if !known || record.Removed {
			return nil, fmt.Errorf("%s is not in the queue", in.Repo)
		}
		var out []v3.Event
		for _, repo := range repos {
			before, _ := s.RepoRecord(repo)
			if next := s.Inheriting(repo, in.Inherit); !sameJSON(before, next) {
				out = append(out, v3.Event{Repo: &next})
			}
		}
		return out, nil
	}
	if in.Repo == v3.Everywhere && in.Options == (v3.Options{}) && !in.Removed {
		return nil, errors.New("* sets the options you name for every repository. Add or remove one by its name")
	}
	var out []v3.Event
	if owner, covers := strings.CutSuffix(in.Repo, "/*"); covers && in.Removed && !record.Removed {
		// Its repositories stay, and so does what it said about them.
		for _, r := range s.Repos() {
			own, _ := s.RepoRecord(r.Repo)
			keeps := own
			keeps.Options = record.With(own.Options)
			if strings.HasPrefix(r.Repo, owner+"/") && !sameJSON(own, keeps) {
				out = append(out, v3.Event{Repo: &keeps})
			}
		}
	}
	next := record
	switch {
	case in.Removed:
		next.Removed, next.Reason = true, in.Reason
	case record.Removed: // whatever has this name now is what the person means
		next = v3.RepoRecord{Options: record.Cautious()}
	}
	next.Repo = in.Repo
	if !in.Removed {
		next.Options = next.With(in.Options)
	}
	if known && sameJSON(record, next) {
		return nil, nil
	}
	allowed := c.fixerStatus()
	if in.FixModel != nil || in.FixEffort != nil {
		if err := allowed.allows(in.Repo, s.RepoSettingsWith(next).Fixes); err != nil {
			return nil, err
		}
	}
	if allowed != nil && in.FixAttempts != nil && *in.FixAttempts > allowed.MaxAttempts {
		return nil, fmt.Errorf("the fixer on %s allows at most %d tries", allowed.Machine, allowed.MaxAttempts)
	}
	if next.ID == 0 && !record.Removed && c.intake != nil {
		next.ID = c.intake.Status().Repositories[in.Repo].ID // removing it drops the scan that knows
	}
	return append(out, v3.Event{Repo: &next}), nil
}

func scopeOf(repo string) v3.Scope {
	if repo == v3.Everywhere {
		return v3.Scope{}
	}
	return v3.Scope{Repo: repo}
}

// listRule finds the rule that lists the reviewers of repo, or of everywhere.
func listRule(s *v3.State, repo string) (rule v3.Rule, known bool, err error) {
	rule = v3.Rule{ID: v3.ReviewersRuleID(scopeOf(repo).Repo), Scope: scopeOf(repo)}
	i := slices.IndexFunc(s.Policy.Rules, func(r v3.Rule) bool { return r.ID == rule.ID })
	if i < 0 {
		return rule, false, nil
	}
	if !sameJSON(s.Policy.Rules[i].Scope, rule.Scope) {
		return rule, true, fmt.Errorf("rule %s covers something else, remove it first", rule.ID)
	}
	return s.Policy.Rules[i], true, nil
}

// deadlineRules finds the rules with a deadline for repo itself. The last one
// counts. A journal that was moved from 2.x has a rule of its own for that.
func deadlineRules(s *v3.State, repo string) []v3.Rule {
	return slices.DeleteFunc(slices.Clone(s.Policy.Rules), func(r v3.Rule) bool {
		return r.Deadline == nil || r.DeadlineFor != "" || r.Expires != nil || !sameJSON(r.Scope, scopeOf(repo))
	})
}

func deadlineRule(s *v3.State, repo string) (rule v3.Rule, known bool) {
	if rules := deadlineRules(s, repo); len(rules) > 0 {
		return rules[len(rules)-1], true
	}
	return rule, false
}

// limitsRule is where a deadline goes that no rule has room for.
func limitsRule(s *v3.State, repo string) v3.Rule {
	rule := v3.Rule{ID: "limits" + strings.TrimPrefix(v3.ReviewersRuleID(scopeOf(repo).Repo), "reviewers"), Scope: scopeOf(repo)}
	for {
		i := slices.IndexFunc(s.Policy.Rules, func(r v3.Rule) bool { return r.ID == rule.ID })
		if i < 0 {
			return rule
		}
		if r := s.Policy.Rules[i]; r.Expires == nil && sameJSON(r.Scope, rule.Scope) && takesDeadline(s, r) {
			return r
		}
		rule.ID += "-2"
	}
}

// takesDeadline reports whether a deadline for everybody fits in rule, which
// covers one place. After the rule for a single reviewer there it would end
// that one's own.
func takesDeadline(s *v3.State, rule v3.Rule) bool {
	for _, r := range s.Policy.Rules {
		if r.ID == rule.ID {
			break
		}
		if r.DeadlineFor != "" && sameJSON(r.Scope, rule.Scope) {
			return false
		}
	}
	return rule.DeadlineFor == ""
}

func (in reviewerList) events(s *v3.State) ([]v3.Event, error) {
	repo := cmp.Or(in.Repo, v3.Everywhere)
	if in.OnTimeout != "" && in.Deadline == nil {
		return nil, errors.New("what happens at the deadline needs a deadline")
	}
	list, listed, err := listRule(s, repo)
	if err != nil {
		return nil, err
	}
	next := list
	next.Reviewers, next.Only = in.Reviewers, len(in.Reviewers) > 0
	if in.Only != nil {
		next.Only = *in.Only
	}
	type change struct{ before, after v3.Rule }
	changes := []change{{list, next}}
	if !in.keepDeadline {
		limits := deadlineRules(s, repo)
		if in.Deadline == nil { // none of them counts any more
			for i := range limits {
				after := limits[i]
				if after.ID == list.ID {
					after = changes[0].after
				}
				after.Deadline, after.OnTimeout = nil, ""
				if after.ID == list.ID {
					changes[0].after = after
				} else {
					changes = append(changes, change{limits[i], after})
				}
			}
		} else {
			// Whichever rule has it keeps it, or that one would overrule this.
			holder := list
			switch {
			case len(limits) > 0:
				holder = limits[len(limits)-1]
			case !takesDeadline(s, list):
				holder = limitsRule(s, repo)
			}
			after := holder
			if holder.ID == list.ID {
				after = changes[0].after
			}
			after.Deadline, after.OnTimeout = in.Deadline, in.OnTimeout
			if holder.ID == list.ID {
				changes[0].after = after
			} else {
				changes = append(changes, change{holder, after})
			}
		}
	}
	var out []v3.Event
	for _, c := range changes {
		if sameJSON(c.before, c.after) {
			continue
		}
		edit := &v3.RuleEdit{ID: c.after.ID, Set: &c.after}
		if sameJSON(c.after, v3.Rule{ID: c.after.ID, Scope: c.after.Scope}) { // it says nothing any more
			if c.before.ID == list.ID && !listed {
				continue
			}
			edit.Set = nil
		}
		out = append(out, v3.Event{RuleEdit: edit})
	}
	return out, nil
}

func clearReviewers(s *v3.State, repo string) (v3.Event, error) {
	if !s.Native() && s.Imported != nil {
		return v3.Event{}, errors.New("this writer follows the fleet record, use crq reviewers")
	}
	rule, known, err := listRule(s, repo)
	if err != nil {
		return v3.Event{}, err
	}
	if !known || len(rule.Reviewers) == 0 {
		return v3.Event{}, errors.New("no reviewers are set there")
	}
	if !sameJSON(rule, v3.Rule{ID: rule.ID, Scope: rule.Scope, Reviewers: rule.Reviewers, Only: rule.Only}) {
		return v3.Event{}, fmt.Errorf("that list also holds other settings, use rule remove %s", rule.ID)
	}
	return v3.Event{RuleEdit: &v3.RuleEdit{ID: rule.ID}}, nil
}

// event records a person's word that a reviewer's account is out, or works
// again. An answer from the reviewer brings it back as well.
func (in accountChange) event(s *v3.State, now time.Time) (v3.Event, error) {
	if !s.Native() {
		return v3.Event{}, errors.New("this writer follows the fleet record, use crq reviewers lift or restore")
	}
	var owners []string
	for _, r := range s.Repos() {
		owner, _, _ := strings.Cut(r.Repo, "/")
		owners = append(owners, owner)
	}
	slices.Sort(owners)
	owners = slices.Compact(owners)
	if in.Owner == "" && len(owners) == 1 {
		in.Owner = owners[0]
	}
	if !slices.Contains(owners, in.Owner) {
		return v3.Event{}, fmt.Errorf("name the account with --account, one of %s", strings.Join(owners, ", "))
	}
	_, out := s.Outages()[in.Reviewer+"/"+in.Owner]
	switch {
	case out == in.Out:
		return v3.Event{}, errUnchanged
	case in.Out:
		means := "marked out by hand"
		if in.Reason != "" {
			means += ": " + in.Reason
		}
		return v3.Event{Outage: &v3.Outage{Reviewer: in.Reviewer, Owner: in.Owner, Since: now, Manual: true, Means: means}}, nil
	}
	return v3.Event{Outage: &v3.Outage{Reviewer: in.Reviewer, Owner: in.Owner, Back: now}}, nil
}
