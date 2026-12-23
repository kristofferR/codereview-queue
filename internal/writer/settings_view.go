package writer

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/dispatch"
)

// settingsView is every setting at one moment, with what comes from where.
type settingsView struct {
	Now          time.Time        `json:"now"`
	Revision     uint64           `json:"revision"`
	Everywhere   ownSettings      `json:"everywhere"`
	Repositories []repositoryView `json:"repositories"`
	Owners       []ownerView      `json:"owners"`
	Removed      []removedView    `json:"removed"`
	Filters      filtersView      `json:"filters"`
	Rules        []ruleView       `json:"rules"`
	Reviewers    []catalogEntry   `json:"reviewers"`
}

// ownSettings is what was set for one place itself.
type ownSettings struct {
	Reviewers map[string]v3.Selection `json:"reviewers,omitempty"`
	Only      bool                    `json:"only,omitempty"`
	Deadline  *v3.Duration            `json:"deadline,omitempty"`
	OnTimeout v3.TimeoutAction        `json:"on_timeout,omitempty"`
	Options   v3.Options              `json:"options"`
}

type repositoryView struct {
	Repo        string      `json:"repo"`
	Open        int         `json:"open"`
	Waiting     int         `json:"waiting"` // for a reviewer
	Own         ownSettings `json:"own"`
	Result      applied     `json:"result"`
	OtherRules  []string    `json:"other_rules"`
	Read        *readView   `json:"read,omitempty"`
	Suggestions []string    `json:"suggestions"`
	// Fixer is left out where the fixer's file covers nothing.
	Fixer *fixerChoice `json:"fixer,omitempty"`
}

// applied is what holds for a pull request that no narrower rule covers.
type applied struct {
	Reviewers []chosen         `json:"reviewers"`
	Deadline  v3.Duration      `json:"deadline"`
	OnTimeout v3.TimeoutAction `json:"on_timeout,omitempty"`
	Options   v3.Switches      `json:"options"`
}

type chosen struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	v3.Selection
	Rule string `json:"rule"`
}

type readView struct {
	At       time.Time `json:"at,omitzero"`
	Archived bool      `json:"archived"`
	Problem  string    `json:"problem,omitempty"`
}

type ownerView struct {
	Repo         string       `json:"repo"`
	Own          ownSettings  `json:"own"`
	Repositories int          `json:"repositories"`
	Fixer        *fixerChoice `json:"fixer,omitempty"` // as for a repository
}

type removedView struct {
	Repo   string `json:"repo"`
	Reason string `json:"reason"`
}

type filtersView struct {
	SkipAuthors []string `json:"skip_authors"`
	SkipLabels  []string `json:"skip_labels"`
	SkipMarker  string   `json:"skip_marker"`
}

type ruleView struct {
	Rule  v3.Rule  `json:"rule"`
	Gives []string `json:"gives"`
	Open  int      `json:"open"`
	// List says that this only holds what a place's own reviewers and deadline
	// already show.
	List bool `json:"list,omitempty"`
}

type catalogEntry struct {
	Name          string      `json:"name"`
	Title         string      `json:"title"`
	Login         string      `json:"login,omitempty"`
	Model         string      `json:"model,omitempty"`
	Effort        string      `json:"effort,omitempty"`
	AskedBy       string      `json:"asked_by"` // comment, itself or worker
	Command       string      `json:"command,omitempty"`
	EstimateCents *int64      `json:"estimate_cents,omitempty"`
	Slots         int         `json:"slots"`
	Interval      v3.Duration `json:"interval"`
	Lease         v3.Duration `json:"lease"`
	SelfStart     v3.Duration `json:"self_start"`
	Cleanup       string      `json:"cleanup"`
	State         string      `json:"state"` // as on the dashboard, or unused
	Until         time.Time   `json:"until,omitzero"`
	Usual         *usual      `json:"usual,omitempty"`
	RequiredIn    int         `json:"required_in"`
	OptionalIn    int         `json:"optional_in"`
	LastAnswer    *lastAnswer `json:"last_answer,omitempty"`
	Accounts      []account   `json:"accounts"`
	About         *about      `json:"about,omitempty"`
}

type lastAnswer struct {
	At  time.Time `json:"at"`
	Key string    `json:"key"`
}

type account struct {
	Owner    string    `json:"owner"`
	Out      bool      `json:"out"`
	Since    time.Time `json:"since,omitzero"`
	Reason   string    `json:"reason,omitempty"`
	Evidence string    `json:"evidence,omitempty"`
	ByHand   bool      `json:"by_hand,omitempty"`
}

type about struct {
	Pitch    string   `json:"pitch"`
	Cost     string   `json:"cost"`
	SuitedTo string   `json:"suited_to"`
	Checked  string   `json:"checked,omitempty"`
	Site     string   `json:"site,omitempty"`
	Docs     string   `json:"docs,omitempty"`
	Setup    []string `json:"setup"`
}

func (c *control) settingsView(s *v3.State, now time.Time) settingsView {
	b := c.board(s, now)
	view := settingsView{Now: now, Revision: s.SettingsRevision(), Everywhere: own(s, v3.Everywhere),
		Repositories: []repositoryView{}, Owners: []ownerView{}, Removed: []removedView{}, Rules: []ruleView{}, Reviewers: []catalogEntry{}}
	f := s.Filters()
	view.Filters = filtersView{append([]string{}, f.SkipAuthors...), append([]string{}, f.SkipLabels...), f.SkipMarker}
	open, waiting := map[string]int{}, map[string]int{}
	for _, d := range b.all {
		open[d.Pull.Repo]++
		if d.Whose.Turn == v3.TurnReviewer {
			waiting[d.Pull.Repo]++
		}
	}
	allowed := c.fixerStatus()
	required, optional, owned := map[string]int{}, map[string]int{}, map[string]int{}
	for _, r := range s.Repos() {
		row := repositoryView{Repo: r.Repo, Open: open[r.Repo], Waiting: waiting[r.Repo], Own: own(s, r.Repo), Result: result(s, r.Repo, now), OtherRules: []string{}, Suggestions: []string{}, Fixer: allowed.choice(r.Repo)}
		for _, choice := range row.Result.Reviewers {
			if choice.Mode == "required" {
				required[choice.Name]++
			} else {
				optional[choice.Name]++
			}
		}
		for _, rule := range s.Policy.Rules {
			if (rule.Scope.Repo == "" || rule.Scope.Repo == r.Repo) && !shown(s, r.Repo, rule) && !shown(s, v3.Everywhere, rule) {
				row.OtherRules = append(row.OtherRules, rule.ID)
			}
		}
		owner, _, _ := strings.Cut(r.Repo, "/")
		owned[owner]++
		view.Repositories = append(view.Repositories, row)
	}
	c.addScans(s, now, view.Repositories)
	for _, r := range s.Owners() {
		view.Owners = append(view.Owners, ownerView{r.Repo, own(s, r.Repo), owned[strings.TrimSuffix(r.Repo, "/*")], allowed.choice(r.Repo)})
	}
	for _, r := range s.RemovedRepos() {
		view.Removed = append(view.Removed, removedView{r.Repo, r.Reason})
	}
	for _, rule := range s.Policy.Rules {
		n := 0
		for _, d := range b.all {
			if rule.Matches(d.Pull, now) {
				n++
			}
		}
		view.Rules = append(view.Rules, ruleView{rule, gives(rule), n, shown(s, cmp.Or(rule.Scope.Repo, v3.Everywhere), rule)})
	}
	last := lastAnswers(s)
	states := map[string]reviewerRow{}
	for _, row := range b.reviewers() {
		states[row.Name] = row
	}
	for _, name := range slices.Sorted(maps.Keys(s.Policy.Reviewers)) {
		cfg := s.Policy.Reviewers[name]
		entry := catalogEntry{Name: name, Title: v3.ReviewerTitle(name), Login: cfg.Login, Model: cfg.Model, Effort: cfg.Effort, AskedBy: "itself",
			Command: cfg.Command, EstimateCents: cfg.EstimateCents, Slots: cfg.Slots, Interval: cfg.Interval, Lease: cfg.Lease, SelfStart: cfg.SelfStart,
			Cleanup: cmp.Or(cfg.Cleanup, "keep"), State: "unused", Usual: usualOf(b.pace(name)), RequiredIn: required[name], OptionalIn: optional[name], Accounts: []account{}}
		switch {
		case cfg.Model != "":
			entry.AskedBy = "worker"
		case cfg.Command != "" && dispatch.SupportsCommand(cfg):
			entry.AskedBy = "comment"
		}
		if row, used := states[name]; used {
			entry.State, entry.Until = row.State, row.Until
		}
		if at, ok := last[name]; ok {
			entry.LastAnswer = &at
		}
		out := map[string]outageRow{}
		for _, o := range outagesOf(s, name) {
			out[o.Owner] = o
		}
		if cfg.Login != "" {
			for _, owner := range slices.Sorted(maps.Keys(owned)) {
				o, isOut := out[owner]
				entry.Accounts = append(entry.Accounts, account{owner, isOut, o.Since, o.Reason, o.Evidence, o.ByHand})
			}
		}
		if v, ok := dialect.VendorFor(cfg.Login); ok && cfg.Login != "" {
			entry.About = &about{Pitch: v.Pitch, Cost: v.Cost, SuitedTo: v.SuitedTo, Checked: dialect.PricesCheckedAt, Site: v.Site, Docs: v.Docs, Setup: append([]string{}, v.Setup...)}
		}
		view.Reviewers = append(view.Reviewers, entry)
	}
	return view
}

// own is what was set for a repository, an owner/* or everywhere itself.
func own(s *v3.State, repo string) ownSettings {
	record, _ := s.RepoRecord(repo)
	out := ownSettings{Options: record.Options}
	if strings.HasSuffix(repo, "/*") {
		return out // only repositories have a list of reviewers
	}
	if rule, known, err := listRule(s, repo); known && err == nil {
		out.Reviewers, out.Only = rule.Reviewers, rule.Only
	}
	if rule, known := deadlineRule(s, repo); known {
		out.Deadline, out.OnTimeout = rule.Deadline, rule.OnTimeout
	}
	return out
}

// shown reports a rule that own has already said everything of.
func shown(s *v3.State, repo string, r v3.Rule) bool {
	if !sameJSON(r.Scope, scopeOf(repo)) {
		return false
	}
	list, _, err := listRule(s, repo)
	limit, _ := deadlineRule(s, repo)
	rest := r
	if err == nil && r.ID == list.ID {
		rest.Reviewers, rest.Only = nil, false
	}
	if r.ID == limit.ID {
		rest.Deadline, rest.OnTimeout = nil, ""
	}
	return sameJSON(rest, v3.Rule{ID: r.ID, Scope: r.Scope})
}

func result(s *v3.State, repo string, now time.Time) applied {
	p := v3.Pull{Target: v3.Target{Repo: repo}}
	r, _ := s.RepoSettings(repo)
	out := applied{Reviewers: []chosen{}, Options: r.Switches}
	out.Deadline, out.OnTimeout = s.Policy.Window(p, now)
	for _, choice := range s.Policy.Choices(p, now) {
		out.Reviewers = append(out.Reviewers, chosen{choice.Name, v3.ReviewerTitle(choice.Name), choice.Selection, choice.Rule})
	}
	return out
}

func lastAnswers(s *v3.State) map[string]lastAnswer {
	out := map[string]lastAnswer{}
	for _, key := range s.Keys() {
		for _, r := range s.Jobs[key].History {
			if !r.Unbound && (r.Result == "clean" || r.Result == "findings") && r.Observed.After(out[r.Reviewer].At) {
				out[r.Reviewer] = lastAnswer{r.Observed, key}
			}
		}
	}
	return out
}

// addScans adds what only the running process knows.
func (c *control) addScans(s *v3.State, now time.Time, rows []repositoryView) {
	if c.intake == nil {
		return
	}
	scans := c.intake.ReviewerStatus(s.Policy, now).Repositories
	for i := range rows {
		scan, ok := scans[rows[i].Repo]
		if !ok {
			continue
		}
		rows[i].Read = &readView{At: scan.CompleteAt, Archived: scan.Archived, Problem: scan.Issue}
		for _, suggestion := range scan.Suggestions {
			rows[i].Suggestions = append(rows[i].Suggestions, suggestion.Reviewer)
		}
	}
}

// previewView is what a list of changes would do.
type previewView struct {
	Repositories []string     `json:"repositories"`
	Pulls        int          `json:"pulls"`
	Asked        []askedPulls `json:"asked"`
	StopWaiting  int          `json:"stop_waiting"`
	StartWaiting int          `json:"start_waiting"`
	Deadlines    int          `json:"deadlines"` // that end at another time, or otherwise
	Text         string       `json:"text"`
}

type askedPulls struct {
	Reviewer string `json:"reviewer"`
	Title    string `json:"title"`
	Pulls    int    `json:"pulls"`
}

func (c *control) preview(s *v3.State, now time.Time, revision *uint64, changes []settingsChange) (previewView, error) {
	if len(changes) == 0 {
		return previewView{}, errors.New("a preview needs something to change")
	}
	e, err := c.changes(s, now, revision, changes)
	next := s
	if err == nil {
		e.At = now
		next, err = s.Try(e)
	} else if errors.Is(err, errUnchanged) {
		err = nil
	}
	if err != nil {
		return previewView{}, err
	}
	if next != s && slices.ContainsFunc(changes, func(change settingsChange) bool { return change.Filters != nil }) {
		refilter(next, s)
	}
	return compare(c.board(s, now), c.board(next, now)), nil
}

// refilter decides again which pull requests the filters leave out, as the next
// read of each would. Their text is not kept, so a new marker cannot be tried.
func refilter(s, was *v3.State) {
	before, after := was.Filters(), s.Filters()
	for key, j := range s.Jobs {
		p := &j.Pull
		switch p.SkipReason {
		case "", v3.SkippedAuthor, v3.SkippedLabel:
			p.SkipReason = after.Excludes(p.Author, "", p.Labels)
		case v3.SkippedByMarker:
			if before.SkipMarker != after.SkipMarker {
				p.SkipReason = after.Excludes(p.Author, "", p.Labels)
			}
		}
		j.Unverified = was.Jobs[key].Unverified // or it is asked on old evidence
	}
}

func compare(before, after *board) previewView {
	view := previewView{Repositories: []string{}, Asked: []askedPulls{}}
	repos := map[string]bool{}
	for _, side := range [][2]*v3.State{{before.s, after.s}, {after.s, before.s}} {
		for _, r := range side[0].Repos() {
			if !side[1].Owns(r.Repo) || !sameJSON(result(side[0], r.Repo, before.now), result(side[1], r.Repo, before.now)) {
				repos[r.Repo] = true
			}
		}
	}
	old := map[string]v3.Decision{}
	for _, d := range before.all {
		old[d.Pull.Key()] = d
	}
	for _, d := range after.all {
		was, waits := old[d.Pull.Key()], d.Whose.Turn == v3.TurnReviewer
		if was.Whose.Code == d.Whose.Code && sameReviewers(was, d) && sameDeadlines(before, after, was, d) {
			continue
		}
		view.Pulls++
		repos[d.Pull.Repo] = true
		if !sameDeadlines(before, after, was, d) {
			view.Deadlines++
		}
		switch waited := was.Whose.Turn == v3.TurnReviewer; {
		case waited && !waits:
			view.StopWaiting++
		case waits && !waited:
			view.StartWaiting++
		}
	}
	view.Repositories = append(view.Repositories, slices.Sorted(maps.Keys(repos))...)
	for _, name := range slices.Sorted(maps.Keys(after.plan)) {
		n := len(slices.DeleteFunc(slices.Clone(after.plan[name]), func(p v3.Planned) bool {
			return slices.ContainsFunc(before.plan[name], func(q v3.Planned) bool { return p.Request == q.Request })
		}))
		if n > 0 {
			view.Asked = append(view.Asked, askedPulls{name, v3.ReviewerTitle(name), n})
		}
	}
	view.Text = view.sentence()
	return view
}

func sameReviewers(a, b v3.Decision) bool {
	return slices.EqualFunc(a.Reviewers, b.Reviewers, func(x, y v3.ReviewerStatus) bool {
		return x.Name == y.Name && x.Selection == y.Selection && x.Status == y.Status
	})
}

// sameDeadlines compares how long the reviewers that still have to answer have,
// and what comes then. One that waits for an earlier stage has no deadline yet,
// only the time it will get.
func sameDeadlines(before, after *board, a, b v3.Decision) bool {
	if p := b.Pull; p.Draft || p.SkipReason != "" || b.Hold != "" {
		return true // nobody is waited for
	}
	for _, x := range a.Reviewers {
		i := slices.IndexFunc(b.Reviewers, func(y v3.ReviewerStatus) bool { return y.Name == x.Name })
		if i < 0 || x.AnsweredHead != "" || x.Mode != "required" || b.Reviewers[i].Mode != "required" {
			continue
		}
		if from, to := x.Deadline, b.Reviewers[i].Deadline; (from == nil) != (to == nil) || from != nil && !from.Equal(*to) {
			return false
		}
		long, then := before.s.Policy.WindowFor(a.Pull, x.Name, before.now)
		if now, late := after.s.Policy.WindowFor(b.Pull, x.Name, before.now); long != now || then != late {
			return false
		}
	}
	return true
}

func (v previewView) sentence() string {
	count := func(n int, one, more string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %s", n, more)
	}
	out := []string{count(len(v.Repositories), "repository changes.", "repositories change.")}
	for _, a := range v.Asked {
		out = append(out, a.Title+" will be asked about "+count(a.Pulls, "open pull request.", "open pull requests."))
	}
	if v.StopWaiting > 0 {
		out = append(out, count(v.StopWaiting, "pull request stops", "pull requests stop")+" waiting for a reviewer.")
	}
	if v.StartWaiting > 0 {
		out = append(out, count(v.StartWaiting, "pull request starts", "pull requests start")+" waiting for a reviewer.")
	}
	if v.Deadlines > 0 {
		out = append(out, "The deadline changes for "+count(v.Deadlines, "open pull request.", "open pull requests."))
	}
	if v.Pulls == 0 {
		out = append(out, "Nothing changes for the open pull requests.")
	}
	return strings.Join(out, " ")
}
