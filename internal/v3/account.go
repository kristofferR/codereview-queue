package v3

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
)

// Outage mirrors the fleet record's word that a reviewer's account cannot
// review at all: out of credits, usage limit, billing. Accounts are keyed by
// repository owner. The writer journals every change it reads from the fleet
// record, so a replay decides exactly as the writer did. A zero Since says
// the account is back.
type Outage struct {
	Reviewer string    `json:"reviewer"`
	Owner    string    `json:"owner"`
	Since    time.Time `json:"since,omitzero"`
	Manual   bool      `json:"manual,omitempty"`
	// Means is what the reviewer's notice says, or a person's reason.
	Means string `json:"means,omitempty"`
	// Evidence is the pull request whose notice marked it out.
	Evidence string `json:"evidence,omitempty"`
	// Back is when the account could review again. Nothing the reviewer said
	// about its account up to then still counts, and a request it left
	// unanswered is asked once more.
	Back time.Time `json:"back,omitzero"`
}

func outageKey(reviewer, owner string) string { return reviewer + "/" + owner }

// Key names the account as `crq reviewers` does, e.g. greptile/kristofferr.
func (o Outage) Key() string { return outageKey(o.Reviewer, o.Owner) }

// AccountStatus is shown on a reviewer whose account is out.
type AccountStatus struct {
	Key      string    `json:"key"`
	State    string    `json:"state"` // out
	Since    time.Time `json:"since"`
	Source   string    `json:"source"` // notice or manual
	Evidence string    `json:"evidence,omitempty"`
	Means    string    `json:"means,omitempty"`
	Restore  string    `json:"restore"`
}

// status describes the outage. login is the reviewer's GitHub login: the
// restore command names it as the fleet does, not by this writer's alias.
func (o Outage) status(login string) *AccountStatus {
	source := "notice"
	if o.Manual {
		source = "manual"
	}
	name := o.Reviewer
	if co, ok := dialect.CoReviewerByName(login); ok {
		name = co.Name
	}
	return &AccountStatus{
		Key: o.Key(), State: "out", Since: o.Since, Source: source, Evidence: o.Evidence, Means: o.Means,
		Restore: "crq reviewers restore " + name + " --account " + o.Owner,
	}
}

// Meaning is why the account is out. A notice says what it means by the bot
// that wrote it.
func (o Outage) Meaning(login string) string { return cmp.Or(o.Means, unableMeans(login)) }

func (o Outage) reason() string {
	return o.Means + " under " + o.Owner + " since " + o.Since.UTC().Format(time.RFC3339)
}

func repoOwner(repo string) string {
	owner, _, _ := strings.Cut(repo, "/")
	return owner
}

// Outages returns the accounts this writer currently treats as out.
func (s *State) Outages() map[string]Outage { return s.outages }

func (s *State) outage(reviewer, repo string) *Outage {
	if o, ok := s.outages[outageKey(reviewer, repoOwner(repo))]; ok {
		o.Means = o.Meaning(s.Policy.Reviewers[reviewer].Login)
		return &o
	}
	return nil
}

// AccountBack is when reviewer's account under repo's owner last came back.
func (s *State) AccountBack(reviewer, repo string) time.Time {
	return s.returns[outageKey(reviewer, repoOwner(repo))]
}

func (s *State) checkOutage(o Outage, version uint8, now time.Time) error {
	if s.Native() && o.Manual {
		if err := s.checkSending(func(r Request) bool { return r.Reviewer == o.Reviewer && repoOwner(r.Repo) == o.Owner }); err != nil {
			return err
		}
	}
	if version < 19 {
		return errors.New("reviewer accounts require journal version 19 or later")
	}
	if _, known := s.Policy.Reviewers[o.Reviewer]; !known || !ValidRepo(o.Owner+"/x") {
		return errors.New("an account needs a known reviewer and a lowercase owner")
	}
	cur, out := s.outages[o.Key()]
	if !o.Back.IsZero() {
		// The writer may only learn of an outage once it is over.
		if version < 20 || !o.Since.IsZero() || o.Manual || o.Means != "" || o.Evidence != "" ||
			o.Back.After(now) || o.Back.Before(cur.Since) || !o.Back.After(s.returns[o.Key()]) {
			return errors.New("a return needs journal version 20 and a new time after the outage began")
		}
		return nil
	}
	switch {
	case o.Since.IsZero() && version >= 20:
		return errors.New("an account that comes back needs the time it did")
	case o.Since.IsZero() && (!out || o.Manual || o.Means != "" || o.Evidence != ""):
		return errors.New("only an account that is out can come back")
	case !o.Since.IsZero() && (o.Manual && o.Evidence != "" || strings.TrimSpace(o.Means) == ""):
		return errors.New("an outage needs what it means, and a person's has no notice")
	}
	return nil
}

func (s *State) acceptOutage(o Outage) {
	since := o.Back
	if cur, out := s.outages[o.Key()]; out {
		since = cur.Since
	}
	if o.Since.IsZero() {
		delete(s.outages, o.Key())
	} else {
		s.outages[o.Key()] = o
	}
	if !o.Back.IsZero() {
		s.returns[o.Key()] = o.Back
	}
	for _, j := range s.Jobs {
		if repoOwner(j.Pull.Repo) != o.Owner {
			continue
		}
		if !o.Back.IsZero() {
			s.askAgain(j, o.Reviewer, since, o.Back)
		}
		s.activate(j)
	}
}

// askAgain reopens reviewer's part of the current round if its account came
// back before it answered. Its response window starts over, because it could
// not have used the old one.
func (s *State) askAgain(j *Job, reviewer string, since, back time.Time) {
	round := j.Rounds[j.Pull.Head]
	e := s.Policy.resolve(j.Pull, s.Now)
	mode := e.reviewers[reviewer].Mode
	if j.Pull.Closed || round == nil || mode == "" || mode == "off" || !round.attempts[reviewer].current.answered.IsZero() {
		return
	}
	if s.Native() && !round.Started.IsZero() && e.windowFor(reviewer).duration > 0 &&
		!s.reviewDeadline(j, e, reviewer, "").After(since) {
		return // its time had run out before the account did
	}
	round.restart(reviewer, s.Now)
	// A refused request waits for the pull request to change. This is one.
	j.Revision = s.Seq
	s.retireUnanswered(j, reviewer, back)
}

// retireUnanswered gives up on a request from before the account came back.
// The account could not review when it arrived, and nobody promises to pick
// it up later. Its charge stays.
func (s *State) retireUnanswered(j *Job, reviewer string, back time.Time) {
	req := Request{j.Pull.Target, reviewer}
	round := j.Rounds[req.Head]
	a := round.attempts[reviewer]
	last, queued := s.commands[s.latestCommand[req]] // a silent request may have had a second comment
	if reviewEvidence(a.current) || queued && (last.Unconfirmed() || last.Outcome.CreatedAt.After(back)) || a.requested.After(back) {
		return
	}
	for id, pending := range s.pending {
		if pending == req {
			delete(s.pending, id)
		}
	}
	delete(s.inFlight, req)
	a.requested = time.Time{}
	s.reduce(req, &a)
	round.attempts[reviewer] = a
}

// settleReturned finishes what askAgain had to leave alone: a command still
// being sent, or whose reply was lost, when the reviewer's account came back.
func (s *State) settleReturned(j *Job, c Command) {
	if j.Pull.Head == c.Head && c.ReservedAt.Before(j.Rounds[c.Head].returned[c.Reviewer]) {
		s.retireUnanswered(j, c.Reviewer, s.AccountBack(c.Reviewer, c.Repo))
	}
}

// FleetRuleID names the rule a transferred writer derives from the fleet
// record's reviewer requirements for repo. Nothing else may use the prefix.
// A rule a person gave that name before version 19 keeps it, and the fleet
// rule takes the ID with the next free "-N" suffix instead.
func FleetRuleID(repo string) string { return repoRuleID("fleet-", repo) }

func repoRuleID(prefix, repo string) string {
	id := prefix + strings.ReplaceAll(repo, "/", ".")
	if len(id) > 72 || !nameRE.MatchString(id) { // leave room for a suffix
		id = prefix + fmt.Sprintf("%x", sha256.Sum256([]byte(repo)))[:32]
	}
	return id
}

// fleetRule is the index of repo's accepted fleet rule, or -1.
func (s *State) fleetRule(repo string) int {
	return slices.IndexFunc(s.Policy.Rules, func(r Rule) bool { return s.fleetRules[r.ID] && r.Scope.Repo == repo })
}

// FleetRule returns the rule that gives repo the selections want, or nil when
// they already apply. The rule is the complete answer: it turns off every
// reviewer any other rule selects on repo that want omits, so replacing it
// can never bring back an imported requirement.
func (s *State) FleetRule(repo string, want map[string]Selection) *Rule {
	sels := maps.Clone(want)
	for _, rule := range s.Policy.Rules {
		if rule.Scope.Repo != repo || s.fleetRules[rule.ID] {
			continue
		}
		for name, sel := range rule.Reviewers {
			if _, ok := sels[name]; !ok && sel.Mode != "" && sel.Mode != "off" {
				sels[name] = Selection{Mode: "off"}
			}
		}
	}
	if i := s.fleetRule(repo); i >= 0 {
		if maps.Equal(s.Policy.Rules[i].Reviewers, sels) {
			return nil
		}
		return &Rule{ID: s.Policy.Rules[i].ID, Scope: Scope{Repo: repo}, Reviewers: sels}
	}
	if !s.writerSelections(repo) && s.selects(repo, sels) {
		return nil // the transfer already says this; no rule needed yet
	}
	id := FleetRuleID(repo)
	for n := 2; s.Policy.ruleIndex(id) >= 0; n++ {
		id = fmt.Sprintf("%s-%d", FleetRuleID(repo), n)
	}
	return &Rule{ID: id, Scope: Scope{Repo: repo}, Reviewers: sels}
}

// writerSelections reports a rule a person added before version 19 that
// selects reviewers on repo. It may cover only some PRs, so only a fleet
// rule after it can say what every PR needs.
func (s *State) writerSelections(repo string) bool {
	for _, rule := range s.Policy.Rules {
		if rule.Scope.Repo == repo && len(rule.Reviewers) > 0 && !s.fleetRules[rule.ID] &&
			(s.Imported == nil || s.Imported.Policy.ruleIndex(rule.ID) < 0) {
			return true
		}
	}
	return false
}

// selects reports whether repo's rules already resolve to sels.
func (s *State) selects(repo string, sels map[string]Selection) bool {
	cur := s.Policy.resolve(Pull{Target: Target{Repo: repo}}, s.Now).reviewers
	on := func(m map[string]Selection) map[string]Selection {
		out := map[string]Selection{}
		for name, sel := range m {
			if sel.Mode != "" && sel.Mode != "off" {
				out[name] = sel
			}
		}
		return out
	}
	return maps.Equal(on(cur), on(sels))
}

// IsFleetRule reports whether a rule ID is reserved for the fleet record.
func IsFleetRule(id string) bool { return strings.HasPrefix(id, "fleet-") }

// checkFleetRule admits the requirements the fleet record sets for one
// transferred repository. It may change who is required, how often and
// whether the repository waits while an account is out. It cannot turn on
// the metered primary where the transfer did not grant it.
func (m *Import) checkFleetRule(r Rule) error {
	repo := r.Scope.Repo
	base := FleetRuleID(repo)
	if !m.Contains(repo) || r.ID != base && !strings.HasPrefix(r.ID, base+"-") || r.Scope.PRs != nil || r.Scope.Stack != "" ||
		r.Scope.Label != "" || r.Scope.Branch != "" || r.Scope.Author != "" {
		return errors.New("a fleet rule covers exactly one transferred repository under its own id")
	}
	if r.Expires != nil || r.Deadline != nil || r.DeadlineFor != "" || r.OnTimeout != "" || r.BudgetCents != nil ||
		r.MaxReviewRounds != nil || r.OnePass != nil || len(r.RetryChecks) != 0 || len(r.SuggestChecks) != 0 || len(r.Reviewers) == 0 {
		return errors.New("a fleet rule only selects reviewers")
	}
	for name, sel := range r.Reviewers {
		if sel.Stage != 0 {
			return errors.New("a fleet rule has no stages")
		}
		if name == m.Primary && sel.Mode != "off" && !m.Grants(repo, name) {
			return fmt.Errorf("the transfer did not grant %s here", name)
		}
	}
	return nil
}

// Grants reports whether the transfer selected reviewer on repo.
func (m *Import) Grants(repo, reviewer string) bool {
	mode := m.Policy.resolve(Pull{Target: Target{Repo: repo}}, time.Time{}).reviewers[reviewer].Mode
	return mode != "" && mode != "off"
}
