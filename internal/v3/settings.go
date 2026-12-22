package v3

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
)

// A native journal owns its settings: which repositories it reviews, who
// reviews them and which accounts can. A journal transferred from v2 keeps
// following that transfer instead.

// RepoSettings is one repository, or "owner/*" for every repository of an
// owner, which the writer then adds one by one. An event replaces the whole
// record.
type RepoSettings struct {
	Repo string `json:"repo"`
	// ID is GitHub's own, which survives a rename. Zero is not known yet.
	ID int64 `json:"id,omitempty"`
	// Removed keeps the repository's history but asks for nothing more.
	Removed bool   `json:"removed,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Autofix lets a worker the writer permits fix it unattended.
	Autofix bool `json:"autofix,omitempty"`
	// Merge is how finished pull requests are merged automatically: merge,
	// squash or rebase. Empty leaves merging to people.
	Merge string `json:"merge,omitempty"`
	// KeepRequests leaves this writer's review requests on the pull request
	// after they are answered. By default it deletes them.
	KeepRequests bool `json:"keep_requests,omitempty"`
	// Commands lets people with write access post /crq commands on its pull
	// requests.
	Commands bool `json:"commands,omitempty"`
	// AutoReport keeps one report comment per pull request up to date.
	AutoReport bool `json:"auto_report,omitempty"`
	// AutoCleanup also archives finished bot comments in that report and
	// then minimizes or deletes them, as each reviewer's cleanup says.
	AutoCleanup bool `json:"auto_cleanup,omitempty"`
}

// ReviewerEdit adds a reviewer or changes how it is asked. Who it is stays
// fixed, because old evidence belongs to that identity.
type ReviewerEdit struct {
	Name string   `json:"name"`
	Set  Reviewer `json:"set"`
}

// Rename moves a repository's settings and rules to the name GitHub uses now.
// Its pull requests are read again there, with what the bots said on them.
type Rename struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func (r RepoSettings) everything() bool {
	owner, all := strings.CutSuffix(r.Repo, "/*")
	return all && ValidRepo(owner+"/x")
}

// Filters keep a pull request out of review wherever it is.
type Filters struct {
	SkipAuthors []string `json:"skip_authors,omitempty"`
	SkipLabels  []string `json:"skip_labels,omitempty"`
	SkipMarker  string   `json:"skip_marker,omitempty"`
}

// Native reports whether the journal owns its settings.
func (s *State) Native() bool { return s.repos != nil }

func (s *State) fenced() bool { return s.Imported != nil && s.Imported.FenceID != "" }

// live writers act on GitHub, so only GitHub's own evidence may change them.
func (s *State) live() bool { return s.Native() || s.fenced() }

// Live reports a journal whose writer acts on GitHub.
func (s *State) Live() bool { return s.live() }

// Owns reports whether this writer may act on repo.
func (s *State) Owns(repo string) bool {
	if s.Native() {
		r, known := s.repos[repo]
		return known && !r.Removed
	}
	return s.fenced() && s.Imported.Contains(repo)
}

// Repos lists the repositories this writer reviews.
func (s *State) Repos() []RepoSettings {
	var out []RepoSettings
	if !s.Native() {
		if s.fenced() {
			for _, repo := range s.Imported.Repos {
				out = append(out, RepoSettings{Repo: repo, Autofix: s.mayAutofix(repo)})
			}
		}
		return out
	}
	for _, repo := range slices.Sorted(maps.Keys(s.repos)) {
		if r := s.repos[repo]; !r.Removed && !r.everything() {
			out = append(out, r)
		}
	}
	return out
}

// Owners lists the "owner/*" records whose repositories the writer adds.
func (s *State) Owners() []RepoSettings {
	var out []RepoSettings
	for _, repo := range slices.Sorted(maps.Keys(s.repos)) {
		if r := s.repos[repo]; !r.Removed && r.everything() {
			out = append(out, r)
		}
	}
	return out
}

// RemovedRepos lists the repositories this queue used to review.
func (s *State) RemovedRepos() []RepoSettings {
	var out []RepoSettings
	for _, repo := range slices.Sorted(maps.Keys(s.repos)) {
		if r := s.repos[repo]; r.Removed {
			out = append(out, r)
		}
	}
	return out
}

// AccountOut reports that reviewer cannot review for repo's owner now.
func (s *State) AccountOut(reviewer, repo string) bool { return s.outage(reviewer, repo) != nil }

// RepoSettings returns repo's record, including a removed one.
func (s *State) RepoSettings(repo string) (RepoSettings, bool) {
	r, known := s.repos[repo]
	return r, known
}

// RepoWithID finds the record of a repository by GitHub's ID, whatever it
// was called when it was added.
func (s *State) RepoWithID(id int64) string {
	for _, repo := range slices.Sorted(maps.Keys(s.repos)) {
		if id != 0 && s.repos[repo].ID == id {
			return repo
		}
	}
	return ""
}

// Filters returns the exclusions this journal owns.
func (s *State) Filters() Filters { return s.filters }

// FixesUnattended reports whether a worker may fix repo by itself. A journal
// that is only replayed or tried out has nobody to ask.
func (s *State) FixesUnattended(repo string) bool { return !s.live() || s.mayAutofix(repo) }

func (s *State) mayAutofix(repo string) bool {
	if s.Native() {
		return s.Owns(repo) && s.repos[repo].Autofix
	}
	return s.Owns(repo) && !slices.Contains(s.Imported.AutofixDisabled, repo)
}

// TakesCommands reports whether people may steer repo from its pull requests.
func (s *State) TakesCommands(repo string) bool { return s.Owns(repo) && s.repos[repo].Commands }

// prior is what an earlier installation did on this pull request.
func (s *State) prior(key string) ImportedJob {
	if j, ok := s.Prior[key]; ok || s.Imported == nil {
		return j
	}
	return s.Imported.Jobs[key]
}

// AlreadyPosted reports a comment that some request already owns, here or
// in an earlier installation.
func (s *State) AlreadyPosted(key string, id int64) bool {
	for _, c := range s.commands {
		if c.Outcome != nil && c.Outcome.CommentID == id {
			return true
		}
	}
	return s.prior(key).HasCommand(id)
}

// v2Primary is the reviewer whose old retries belong to v2's own queue.
func (s *State) v2Primary() string {
	if s.Imported == nil {
		return ""
	}
	return s.Imported.Primary
}

// metered reports a reviewer whose requests share a limited allowance.
func (s *State) metered(name string) bool {
	if s.Native() {
		return s.Policy.Reviewers[name].Slots > 0
	}
	return s.Imported != nil && name == s.Imported.Primary
}

// slotLease is how long a request keeps a limited reviewer's slot. A native
// journal always has one, or a lost request would block everyone else's.
func (s *State) slotLease(name string) time.Duration {
	if s.Native() {
		cfg := s.Policy.Reviewers[name]
		if cfg.Slots > 0 && cfg.Lease == 0 {
			return time.Hour
		}
		return time.Duration(cfg.Lease)
	}
	if s.metered(name) {
		return time.Duration(s.Imported.InflightTimeout)
	}
	return 0
}

// PolicyFor is the revision of the rules that can affect repo. Changing
// one repository never disturbs work in another.
func (s *State) PolicyFor(repo string) uint64 {
	if !s.Native() {
		return s.PolicyRevision
	}
	return max(s.policyBase, s.repoPolicy[repo])
}

func (s *State) checkSettings(e Event) error {
	if e.Version < 21 {
		return errors.New("settings in the journal require version 21 or later")
	}
	if s.fenced() {
		return errors.New("this journal follows its transfer from v2, migrate it before changing settings here")
	}
	switch {
	case e.Repo != nil:
		r := e.Repo
		if !ValidRepo(r.Repo) && !r.everything() {
			return errors.New("use a lowercase owner/repo or owner/*")
		}
		if r.Removed != (strings.TrimSpace(r.Reason) != "") || r.Removed && (r.Autofix || r.Commands || r.Merge != "" || r.KeepRequests || r.AutoReport || r.AutoCleanup) {
			return errors.New("removing a repository needs a reason and nothing else")
		}
		if r.Merge != "" && !ValidMergeMethod(r.Merge) {
			return errors.New("merge pull requests with merge, squash or rebase")
		}
		if r.AutoCleanup && !r.AutoReport {
			return errors.New("auto_cleanup archives comments in the report, so it needs auto_report")
		}
		if s.learnsID(*r) {
			return nil
		}
		if !s.Native() && len(s.Jobs) > 0 {
			// Those jobs hold verdicts somebody typed in.
			return errors.New("start a new journal, this one was used without GitHub's own evidence")
		}
		if _, known := s.repos[r.Repo]; r.Removed && !known {
			return fmt.Errorf("%s is not in the queue", r.Repo)
		}
		return s.checkSettled(r.Repo)
	case e.Rename != nil:
		if _, known := s.repos[e.Rename.From]; !known || !ValidRepo(e.Rename.From) || !ValidRepo(e.Rename.To) {
			return errors.New("a rename needs a repository in the queue and its new name")
		}
		if e.Rename.From == e.Rename.To {
			return errors.New("that is its name already")
		}
		if err := errors.Join(s.checkSettled(e.Rename.To), s.checkSettled(e.Rename.From)); err != nil {
			return err
		}
		_, err := s.renamedJobs(e.Rename.From, e.Rename.To)
		return err
	case e.ReviewerEdit != nil:
		p := s.withReviewer(*e.ReviewerEdit)
		if err := s.validatePolicy(p); err != nil {
			return err
		}
		if _, known := s.Policy.Reviewers[e.ReviewerEdit.Name]; !known {
			return nil // no rule can name it yet
		}
		return s.checkSettled("")
	case e.Filters != nil:
		for _, list := range [][]string{e.Filters.SkipAuthors, e.Filters.SkipLabels} {
			for i, v := range list {
				if strings.TrimSpace(v) != v || v == "" || v != strings.ToLower(v) || slices.Contains(list[:i], v) {
					return errors.New("filters need distinct, lowercase, non-empty names")
				}
			}
		}
		return s.checkSending(func(Request) bool { return true })
	}
	return nil
}

// learnsID reports a record that only adds GitHub's ID. It changes nothing
// for the pull requests there.
func (s *State) learnsID(r RepoSettings) bool {
	cur, known := s.repos[r.Repo]
	cur.ID = r.ID
	return known && cur == r
}

func (s *State) acceptSettings(e Event) {
	switch {
	case e.Repo != nil && s.learnsID(*e.Repo):
		s.repos[e.Repo.Repo] = *e.Repo
	case e.Rename != nil:
		s.rename(e.Rename.From, e.Rename.To)
	case e.Repo != nil:
		if !s.Native() {
			s.repos, s.repoPolicy, s.policyBase = map[string]RepoSettings{}, map[string]uint64{}, s.PolicyRevision
			s.Policy.Rules = slices.Clone(s.Policy.Rules)
			slices.SortStableFunc(s.Policy.Rules, func(a, b Rule) int { return CompareScopes(a.Scope, b.Scope) })
		}
		s.repos[e.Repo.Repo] = *e.Repo
		delete(s.renames, e.Repo.Repo) // the name is in use again
		for _, j := range s.Jobs {
			if j.Pull.Repo == e.Repo.Repo {
				j.Revision = s.Seq
				s.activate(j)
			}
		}
	case e.ReviewerEdit != nil:
		_, known := s.Policy.Reviewers[e.ReviewerEdit.Name]
		if s.Policy = s.withReviewer(*e.ReviewerEdit); known {
			s.repolicy("")
		}
	case e.Filters != nil:
		s.filters = *e.Filters
		// Whether a pull request is excluded was decided when it was read.
		for _, j := range s.Jobs {
			j.Revision, j.Unverified = s.Seq, true
			s.activate(j)
		}
	}
}

// rename leaves nothing under the old name, which another repository may
// take. What a person already said about the new name wins.
func (s *State) rename(from, to string) {
	r := s.repos[from]
	delete(s.repos, from)
	if cur, known := s.repos[to]; known {
		cur.ID = cmp.Or(r.ID, cur.ID)
		r = cur
	}
	r.Repo = to
	s.repos[to] = r
	var rules []Rule
	for _, rule := range s.Policy.Rules {
		if rule.Scope.Repo == from {
			rule.Scope.Repo = to
			if rule.ID == ReviewersRuleID(from) {
				id := ReviewersRuleID(to)
				if s.Policy.ruleIndex(id) >= 0 { // the new name was given its own list
					rule.Reviewers, rule.Only = nil, false
					if reflect.DeepEqual(rule, Rule{ID: rule.ID, Scope: rule.Scope}) {
						continue
					}
					for n := 2; s.Policy.ruleIndex(id) >= 0; n++ {
						id = fmt.Sprintf("%s-%d", ReviewersRuleID(to), n)
					}
				}
				if spent := s.Usage[rule.ID]; spent != 0 {
					s.Usage[id] += spent // its budget is not new
					delete(s.Usage, rule.ID)
				}
				rule.ID = id
			}
		}
		rules = append(rules, rule)
	}
	s.Policy.Rules = rules
	if s.renames == nil {
		s.renames = map[string]string{}
	}
	for old, now := range s.renames {
		if now == from {
			s.renames[old] = to
		}
	}
	s.renames[from] = to
	delete(s.renames, to)
	delete(s.repoPolicy, from)
	s.moveJobs(from, to)
	s.repolicy(to)
}

// moveJobs gives every pull request its new name, with claims, holds, history,
// requests and reports. It goes through the snapshot, which holds everything
// a restart needs, so nothing can be left behind for whatever takes the old
// name.
func (s *State) moveJobs(from, to string) {
	n, err := s.renamedJobs(from, to)
	if err != nil {
		panic(err) // checkSettings has just done the same
	}
	version := s.version
	*s = *n.state()
	s.version = version
	for _, j := range s.Jobs {
		if j.Pull.Repo == to {
			j.Revision, j.Unverified = s.Seq, true // read it again under its new name
		}
	}
}

func (s *State) renamedJobs(from, to string) (*Snapshot, error) {
	n, err := s.Snapshot()
	if err != nil {
		return nil, err
	}
	// A pull request may have been read under both names. Keep the record
	// somebody relies on. Otherwise keep the new one if a reviewer was asked
	// there, and the one with the older history if not.
	asked, used, known, gone := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, c := range n.Commands {
		asked[c.Key()] = true
	}
	for _, p := range n.Pending {
		used[p.Key()] = true
	}
	for _, l := range n.InFlight {
		if l.Until.IsZero() || l.Until.After(n.Now) {
			used[l.Key()] = true
		}
	}
	for _, j := range n.Jobs {
		known[j.Pull.Key()] = true
		if j.Hold != "" || j.Work != nil && !j.Work.Acknowledged {
			used[j.Pull.Key()] = true
		}
	}
	for _, j := range n.Jobs {
		old, now := j.Pull.Key(), Key(to, j.Pull.PR)
		switch {
		case j.Pull.Repo != from || !known[now]:
		case used[old] && used[now]:
			return nil, fmt.Errorf("%s and %s are the same pull request and both are in use, settle one of them first", old, now)
		case used[now] || !used[old] && asked[now]:
			gone[old] = true
		default:
			gone[now] = true
		}
	}
	n.drop(gone)
	// The copy keeps readers of the old state safe from the edits below.
	data, err := json.Marshal(n)
	if err != nil {
		return nil, err
	}
	n = new(Snapshot)
	if err := json.Unmarshal(data, n); err != nil {
		return nil, err
	}
	v := reflect.ValueOf(n).Elem()
	for i := range v.NumField() {
		switch v.Type().Field(i).Name {
		case "Imported", "Policy", "FleetRules", "Repos", "RepoPolicy", "Renames": // settings, moved by rename
		default:
			renameRefs(v.Field(i), from, to)
		}
	}
	return n, n.Validate()
}

// renameRefs replaces a repository name, and pull request keys under it,
// wherever they are a whole value or map key.
func renameRefs(v reflect.Value, from, to string) {
	now := func(s string) string {
		if repo, pr, isKey := strings.Cut(s, "#"); repo == from {
			if !isKey {
				return to
			}
			if _, err := strconv.Atoi(pr); err == nil {
				return to + "#" + pr
			}
		}
		return s
	}
	switch v.Kind() {
	case reflect.String:
		if s := now(v.String()); s != v.String() {
			v.SetString(s)
		}
	case reflect.Pointer:
		if !v.IsNil() {
			renameRefs(v.Elem(), from, to)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			// A branch can have any name, also that of its repository.
			if f := v.Type().Field(i); f.IsExported() && !strings.HasSuffix(f.Name, "Branch") && f.Name != "StackBase" {
				renameRefs(v.Field(i), from, to)
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			renameRefs(v.Index(i), from, to)
		}
	case reflect.Map:
		for _, key := range v.MapKeys() {
			value := reflect.New(v.Type().Elem()).Elem()
			value.Set(v.MapIndex(key))
			renameRefs(value, from, to)
			if key.Kind() == reflect.String && now(key.String()) != key.String() {
				v.SetMapIndex(key, reflect.Value{})
				key = reflect.ValueOf(now(key.String())).Convert(v.Type().Key())
				if v.MapIndex(key).IsValid() {
					continue // the new name has its own
				}
			}
			v.SetMapIndex(key, value)
		}
	}
}

// FormerRepos are the names a repository had before.
func (s *State) FormerRepos(repo string) []string {
	var out []string
	for _, old := range slices.Sorted(maps.Keys(s.renames)) {
		if s.renames[old] == repo {
			out = append(out, old)
		}
	}
	return out
}

// CurrentRepo is what a repository is called now. Checkouts keep using the
// old name, because GitHub redirects it.
func (s *State) CurrentRepo(repo string) string {
	if now, renamed := s.renames[repo]; renamed {
		return now
	}
	return repo
}

func (s *State) withReviewer(e ReviewerEdit) Policy {
	p := s.Policy
	p.Reviewers = maps.Clone(p.Reviewers)
	if p.Reviewers == nil {
		p.Reviewers = map[string]Reviewer{}
	}
	p.Reviewers[e.Name] = e.Set
	return p
}

// repolicy records that the rules for repo changed, or for every repository.
func (s *State) repolicy(repo string) {
	s.PolicyRevision = s.Seq
	if s.Native() {
		if repo == "" {
			s.policyBase = s.Seq
		} else {
			s.repoPolicy[repo] = s.Seq
		}
	}
	for _, j := range s.Jobs {
		if s.Native() && repo != "" && j.Pull.Repo != repo {
			continue
		}
		if s.Native() && j.Work != nil && !j.Work.Acknowledged && j.Work.Runner == "manual" {
			// Its owner asks again before pushing, under the new rules.
			j.Work.PolicyRevision = s.PolicyFor(j.Pull.Repo)
		}
		s.activate(j)
	}
}

// ErrSending asks for another try once the request being sent has an outcome.
var ErrSending = errors.New("settle unconfirmed review dispatch before changing policy")

// checkSettled refuses a policy change under work that cannot notice it:
// an unattended fix, a pending report or merge, or a request being sent. An empty
// repo covers all of them.
func (s *State) checkSettled(repo string) error {
	for _, key := range s.Keys() {
		j := s.Jobs[key]
		if repo != "" && j.Pull.Repo != repo {
			continue
		}
		if w := j.Work; w != nil && !w.Acknowledged && w.Runner != "manual" {
			return fmt.Errorf("settle work receipt %d on %s before changing policy", w.Receipt, key)
		}
		if s.reportFence(key) != nil {
			return fmt.Errorf("settle the report on %s before changing policy", key)
		}
		if j.merging() {
			return fmt.Errorf("%s is being merged automatically, change policy once it is merged, closed or has a new commit", key)
		}
	}
	return s.checkSending(func(r Request) bool { return repo == "" || r.Repo == repo })
}

func (s *State) checkSending(affected func(Request) bool) error {
	for id, req := range s.pending {
		if c, ok := s.commands[id]; ok && c.Unconfirmed() && affected(req) {
			return ErrSending
		}
	}
	return nil
}

// ReviewersRuleID names the rule that lists a repository's reviewers, or
// everyone's when repo is empty.
func ReviewersRuleID(repo string) string {
	if repo == "" {
		return "reviewers"
	}
	return repoRuleID("reviewers-", repo)
}

// CompareScopes orders rules from the widest scope to the narrowest. A rule
// for one pull request beats one for its label, which beats its repository's,
// no matter which was added last. A label in one repository beats that label
// everywhere, and a label on one branch beats the label alone.
func CompareScopes(a, b Scope) int { return slices.Compare(a.rank(), b.rank()) }

func (s Scope) rank() []int {
	picks := 0
	for _, v := range []string{s.Stack, s.Label, s.Branch, s.Author} {
		if v != "" {
			picks++
		}
	}
	tier := 0
	switch {
	case len(s.PRs) > 0:
		tier = 4
	case picks > 0 && s.Repo != "":
		tier = 3
	case picks > 0:
		tier = 2
	case s.Repo != "":
		tier = 1
	}
	prs := slices.Compact(slices.Sorted(slices.Values(s.PRs)))
	return []int{tier, -len(prs), picks}
}

// place applies an edit to a native policy. A rule keeps its position
// unless its scope got wider or narrower.
func (p Policy) place(edit RuleEdit) Policy {
	i := p.ruleIndex(edit.ID)
	if edit.Set == nil || i >= 0 && CompareScopes(p.Rules[i].Scope, edit.Set.Scope) == 0 {
		return p.edited(edit)
	}
	if i >= 0 {
		p = p.edited(RuleEdit{ID: edit.ID})
	}
	at := slices.IndexFunc(p.Rules, func(r Rule) bool { return CompareScopes(r.Scope, edit.Set.Scope) > 0 })
	if at < 0 {
		at = len(p.Rules)
	}
	p.Rules = slices.Insert(slices.Clone(p.Rules), at, *edit.Set)
	return p
}

// ruleRepos are the repositories an edit can affect, including the one a
// moved rule leaves. An empty name means all of them.
func (s *State) ruleRepos(edit RuleEdit) map[string]bool {
	repos := map[string]bool{}
	if i := s.Policy.ruleIndex(edit.ID); i >= 0 {
		repos[s.Policy.Rules[i].Scope.Repo] = true
	}
	if edit.Set != nil {
		repos[edit.Set.Scope.Repo] = true
	}
	return repos
}

func (s *State) acceptRule(edit RuleEdit) {
	repos := s.ruleRepos(edit)
	s.Policy = s.Policy.place(edit)
	for _, repo := range slices.Sorted(maps.Keys(repos)) {
		s.repolicy(repo)
	}
}

// nativeDenied applies what an earlier installation left on this head.
func (s *State) nativeDenied(d *Decision, r *ReviewerStatus, now time.Time) bool {
	if !s.Owns(d.Pull.Repo) {
		r.Status, r.Reason = "observing", "the repository was removed from the queue"
		return true
	}
	old := s.prior(d.Pull.Key())
	if !sameImportedHead(old.Head, d.Pull.Head) {
		return false
	}
	round := s.Jobs[d.Pull.Key()].Rounds[d.Pull.Head]
	if old.Finalized && !round.confirmedAfter(r.Name).After(old.ConfirmationAfter) && round.attempts[r.Name].current.result != "retry" {
		r.Status, r.Reason = "observing", "this commit was finished before the migration, verify the old review before requesting another"
		return true
	}
	if old.RetryAt.After(now) && s.metered(r.Name) {
		r.Status, r.RetryAfter, r.Window = "cooldown", old.RetryAt, "retry from before the migration"
		r.Reason = r.Window + ", recheck at " + old.RetryAt.UTC().Format(time.RFC3339)
		d.recheck(old.RetryAt, now)
		return true
	}
	return false
}

// nativeDeadline ends a reviewer's response window. A rule that says what
// happens then limits the whole wait from the start of the reviewer's stage,
// whatever keeps crq from asking. Any other window is the reviewer's time to
// answer: it runs from the request, and before that from when the stage
// opened, standing still while the reviewer cannot be asked. Nothing that
// happens after it ended can open it again.
func (s *State) nativeDeadline(r *Round, name string, w reviewWindow, opened time.Time) time.Time {
	if at, kept := r.opened[name]; kept {
		opened = at
	}
	window := w.duration
	if w.action != "" {
		return latest(r.Started, opened, r.confirmedAfter(name), r.returned[name]).Add(time.Duration(window))
	}
	a := r.attempts[name]
	from := latest(r.Started, r.returned[name], a.requested)
	if !a.requested.IsZero() && a.current.result != "retry" {
		return from.Add(time.Duration(window))
	}
	from = latest(from, opened, s.askAfter(r, name))
	end := from.Add(time.Duration(window))
	spans := s.busy[name]
	for _, b := range spans[sort.Search(len(spans), func(i int) bool { return spans[i].to.After(from) }):] {
		if !b.from.Before(end) {
			break
		}
		end = end.Add(b.to.Sub(latest(b.from, from)))
	}
	return end
}

// stageOpened is when the reviewers of a stage could first be asked: once
// every required reviewer before it had answered, was skipped at its deadline
// or had its account go out. It says nothing about whether that has happened.
func (s *State) stageOpened(j *Job, e effective, stage int, except string) time.Time {
	r := j.Rounds[j.Pull.Head]
	opened := r.Started
	for _, before := range e.stages(stage) {
		next := opened
		for name, sel := range e.reviewers {
			if sel.Stage != before || sel.Mode != "required" || name == except {
				continue
			}
			a, w := r.attempts[name].current, e.windowFor(name)
			var end time.Time
			if w.duration > 0 {
				end = s.nativeDeadline(r, name, w, opened)
			}
			switch {
			case !reviewEvidence(a) && s.outage(name, j.Pull.Repo) != nil:
				next = latest(next, s.outage(name, j.Pull.Repo).Since)
			case w.action == TimeoutSkip && !end.IsZero() && (a.answered.IsZero() || end.Before(a.answered)):
				next = latest(next, end) // a late answer does not reopen the next stage
			default:
				next = latest(next, a.answered)
			}
		}
		opened = next
	}
	return opened
}

// keepStages remembers, before e changes anything, when the stage opened for
// every reviewer whose window is running. An earlier reviewer can lose the
// answer that opened it, by running again or being asked again, and a rule can
// stop requiring it. None of that may cut short or extend a window that has
// begun. A reviewer that has not begun gets its window when its stage opens.
func (s *State) keepStages(e Event) {
	if j := s.Jobs[s.about(e)]; j != nil {
		s.keepStage(j)
	} else if e.RuleEdit != nil || e.Outage != nil {
		for _, j := range s.Jobs {
			s.keepStage(j)
		}
	}
}

func (s *State) keepStage(j *Job) {
	r, e := j.Rounds[j.Pull.Head], s.Policy.resolve(j.Pull, s.Now)
	staged := false
	for _, sel := range e.reviewers {
		staged = staged || sel.Mode != "off" && len(e.stages(sel.Stage)) > 0
	}
	if !staged {
		return
	}
	summaryOnly, _ := s.summaryOnlyPrimary(j, e, s.Now)
	for _, status := range s.reviewDecision(j, s.Now, s.occupied(s.Now)).Reviewers {
		a := r.attempts[status.Name]
		if _, kept := r.opened[status.Name]; kept || status.Deadline == nil || a.requested.IsZero() && a.current.result == "" {
			continue
		}
		if r.opened == nil {
			r.opened = map[string]time.Time{}
		}
		r.opened[status.Name] = s.stageOpened(j, e, status.Stage, summaryOnly)
	}
}

// stages lists the stages before the given one that have reviewers.
func (e effective) stages(before int) []int {
	var out []int
	for _, sel := range e.reviewers {
		if sel.Mode != "off" && sel.Stage < before && !slices.Contains(out, sel.Stage) {
			out = append(out, sel.Stage)
		}
	}
	slices.Sort(out)
	return out
}

// askAfter is when a reviewer that may start by itself has had its chance.
func (s *State) askAfter(r *Round, name string) time.Time {
	return latest(r.Started, r.confirmedAfter(name), r.returned[name]).Add(time.Duration(s.Policy.Reviewers[name].SelfStart))
}

func latest(times ...time.Time) time.Time {
	return slices.MaxFunc(times, time.Time.Compare)
}

// nativeLease is when a request sent at the given time gives its slot back.
func (s *State) nativeLease(name string, sent time.Time, window Duration) time.Time {
	var end time.Time
	if window > 0 {
		end = sent.Add(time.Duration(window))
	}
	if lease := s.slotLease(name); lease > 0 && (end.IsZero() || sent.Add(lease).Before(end)) {
		end = sent.Add(lease)
	}
	return end
}

// span is a time a reviewer could not be asked, by an allowance, its pacing
// or because every slot was taken. An open one ends when that is expected to.
type span struct{ from, to time.Time }

func (s *State) noteBusy() {
	for name, cfg := range s.Policy.Reviewers {
		until := s.availableAt(name)
		if cfg.Slots > 0 {
			var ends []time.Time
			for req, end := range s.inFlight {
				if req.Reviewer != name {
					continue
				}
				if end.IsZero() { // sent before the limit was set
					end = s.Now.Add(s.slotLease(name))
					s.inFlight[req] = end
				}
				if end.After(s.Now) {
					ends = append(ends, end)
				}
			}
			if n := len(ends) - cfg.Slots; n >= 0 {
				slices.SortFunc(ends, time.Time.Compare)
				until = latest(until, ends[n])
			}
		}
		spans := s.busy[name]
		if n := len(spans) - 1; n >= 0 && spans[n].to.After(s.Now) {
			spans[n].to = latest(until, s.Now)
		} else if until.After(s.Now) {
			s.busy[name] = append(s.trimmed(spans), span{s.Now, until})
		}
	}
}

// trimmed drops what ended before any open round began. A closed pull request
// can reopen and needs its own, so the last month always stays.
func (s *State) trimmed(spans []span) []span {
	oldest := s.Now.Add(-30 * 24 * time.Hour)
	if len(spans) == 0 || !spans[0].to.Before(oldest) {
		return spans
	}
	for _, j := range s.Jobs {
		if at := j.Rounds[j.Pull.Head].Started; !j.Pull.Closed && s.Owns(j.Pull.Repo) && !at.IsZero() && at.Before(oldest) {
			oldest = at
		}
	}
	return slices.DeleteFunc(spans, func(b span) bool { return b.to.Before(oldest) })
}

// noteAccounts keeps a native journal's record of which reviewer accounts
// can review, from what each pull request shows. Observations arrive in any
// order, so only the times GitHub reports decide.
func (s *State) noteAccounts(p Pull, reviews []Review) {
	owner := repoOwner(p.Repo)
	answer := func(name string, at time.Time) {
		key := outageKey(name, owner)
		if at.After(s.answered[key]) {
			s.answered[key] = at
		}
	}
	for _, r := range reviews {
		switch {
		case r.AccountOut:
			if key := outageKey(r.Reviewer, owner); r.Observed.After(s.noticed[key]) {
				s.noticed[key] = r.Observed
			}
		case !r.Unbound && (r.Result == "clean" || r.Result == "findings"):
			answer(r.Reviewer, r.Observed)
		}
	}
	for name, w := range p.Prior {
		answer(name, w.Observed)
	}
	for _, c := range p.PriorSummaries {
		answer(c.Reviewer, c.Completed)
	}
	for _, name := range slices.Sorted(maps.Keys(s.Policy.Reviewers)) {
		key := outageKey(name, owner)
		cur, out := s.outages[key]
		notice, answer := s.noticed[key], s.answered[key]
		switch {
		case !out && notice.After(answer) && notice.After(s.returns[key]):
			s.acceptOutage(Outage{Reviewer: name, Owner: owner, Since: notice, Evidence: p.Key()})
		case out && answer.Equal(cur.Since) && !answer.Before(notice):
			delete(s.outages, key) // an answer wins a tie, so it never was out
		case out && answer.After(cur.Since) && !answer.Before(notice):
			s.acceptOutage(Outage{Reviewer: name, Owner: owner, Back: answer})
		}
	}
}

func unableMeans(login string) string {
	if co, ok := dialect.CoReviewerByName(strings.ToLower(login)); ok && co.UnableMeans != "" {
		return co.UnableMeans
	}
	return "account cannot review"
}
