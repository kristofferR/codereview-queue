package v3

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Activity is one thing that happened, for a person to read. Kind says what,
// and the rest is only what its sentence needs. No decision looks at it.
type Activity struct {
	Seq  uint64    `json:"seq"`
	At   time.Time `json:"at"`
	Kind string    `json:"kind"`
	Key  string    `json:"key,omitempty"`  // the pull request it is about
	Repo string    `json:"repo,omitempty"` // or the place a setting is for
	Who  string    `json:"who,omitempty"`  // a reviewer, an agent or a person
	N    int       `json:"n,omitempty"`    // findings
	Note string    `json:"note,omitempty"` // what else is known of this kind
	Bad  bool      `json:"bad,omitempty"`  // it did not go as it should
	Of   time.Time `json:"of,omitzero"`    // when a reviewer answered, by GitHub's clock
}

// keepActivity is how many entries stay. A busy queue adds some hundred an hour.
const keepActivity = 5000

// Activity lists what happened, oldest first. The caller must not change it.
func (s *State) Activity() []Activity { return s.activity }

func (s *State) happened(kind string, a Activity) {
	a.Seq, a.At, a.Kind, a.Note = s.Seq, s.Now, kind, shortened(a.Note, 200)
	if n := len(s.activity); n > 0 && s.activity[n-1] == a {
		return // two changes of one batch
	}
	if s.activity = append(s.activity, a); len(s.activity) > keepActivity+keepActivity/4 {
		cut := len(s.activity) - keepActivity
		for cut > 0 && s.activity[cut].Seq == s.activity[cut-1].Seq { // one record stays whole
			cut--
		}
		s.activity = slices.Clone(s.activity[cut:])
	}
}

func shortened(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit]) + "…"
}

// glimpse is what an event may change, from before it does.
type glimpse struct {
	key       string
	seen      bool // the pull request was there
	pull      Pull
	hold      string
	work      Work
	cancelled bool // the round of the current commit
	merge     MergeRecord
	answers   map[string]verdict // on the commit the event is about
	until     map[string]time.Time
	outages   map[string]Outage
	asked     *Delivery
	finding   string

	// Of a setting.
	repo  RepoRecord
	rule  Rule
	known bool
	ids   bool // it only learns GitHub's ID
}

func (s *State) glimpse(e Event) glimpse {
	g := glimpse{key: s.about(e), until: maps.Clone(s.Until), outages: maps.Clone(s.outages)}
	if e.Delivery != nil {
		g.asked = s.commands[e.Delivery.Handoff].Outcome
	}
	switch {
	case e.Repo != nil:
		g.repo, g.known = s.repos[e.Repo.Repo]
		g.ids = s.learnsID(*e.Repo)
	case e.ReviewerEdit != nil:
		_, g.known = s.Policy.Reviewers[e.ReviewerEdit.Name]
	case e.RuleEdit != nil:
		if i := s.Policy.ruleIndex(e.RuleEdit.ID); i >= 0 {
			g.rule, g.known = s.Policy.Rules[i], true
		}
	}
	j := s.Jobs[g.key]
	if j == nil {
		return g
	}
	g.seen, g.pull, g.hold = true, j.Pull, j.Hold
	g.cancelled = j.Rounds[j.Pull.Head].isCancelled()
	if j.Work != nil {
		g.work = *j.Work
	}
	if j.merge != nil {
		g.merge = *j.merge
	}
	if e.Resolve != nil {
		g.finding = j.open[j.finding(e.Resolve.ID)].Title
	}
	head := j.Pull.Head
	if e.Pull != nil {
		head = e.Pull.Head
	}
	if r := j.Rounds[head]; r != nil {
		g.answers = make(map[string]verdict, len(r.attempts))
		for name, a := range r.attempts {
			g.answers[name] = a.current
		}
	}
	return g
}

// note remembers what e did, now that it is done.
func (s *State) note(e Event, was glimpse) {
	s.noteSetting(e, was)
	for _, key := range slices.Sorted(maps.Keys(s.outages)) {
		if o := s.outages[key]; was.outages[key].Since.IsZero() {
			s.happened("account_out", Activity{Key: o.Evidence, Who: o.Reviewer, Note: o.Owner})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(was.outages)) {
		if o := was.outages[key]; s.outages[key].Since.IsZero() {
			s.happened("account_back", Activity{Who: o.Reviewer, Note: o.Owner})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Until)) {
		if s.Until[name].After(s.Now) && !was.until[name].After(s.Now) {
			s.happened("limited", Activity{Key: was.key, Who: name})
		}
	}
	j := s.Jobs[was.key]
	if j == nil {
		return
	}
	if e.Pull != nil {
		s.notePull(j, was)
	}
	s.noteAsking(e, was)
	if e.Pull != nil && !was.seen && !j.recent(s.Now) {
		return // what it was told long ago is no news
	}
	s.noteAnswers(j, was)
	s.noteWork(j, was)
	s.noteSteering(e, j, was)
	if e.Pull != nil {
		s.noteClosed(j, was)
	}
}

// recent reports a pull request that has just been opened. One that was not is
// older than its repository's place in the queue.
func (j *Job) recent(now time.Time) bool {
	return !j.Pull.Opened.IsZero() && now.Before(j.Pull.Opened.Add(time.Hour))
}

func (s *State) notePull(j *Job, was glimpse) {
	p, key := j.Pull, was.key
	switch {
	case !was.seen && p.Closed:
	case !was.seen && j.recent(s.Now):
		s.happened("opened", Activity{Key: key, Who: p.Author})
	case !was.seen:
		s.happened("opened", Activity{Key: key, Note: "found"})
	case was.pull.Closed && !p.Closed:
		s.happened("opened", Activity{Key: key, Note: "again"})
	}
	fixed := j.Work != nil && j.Work.Commit == p.Head && j.Work.Pushed && !was.work.Pushed // which says it already
	if was.seen && was.pull.Head != p.Head && !fixed {
		s.happened("pushed", Activity{Key: key, Note: p.Head[:min(7, len(p.Head))]})
	}
}

func (s *State) noteClosed(j *Job, was glimpse) {
	p, key := j.Pull, was.key
	// The outcome of a merge that crq asked for says it instead.
	ours := j.merge != nil && p.Merged && p.Head == j.merge.Head && (j.merge.Status == MergeMerged || j.merging())
	if was.seen && !was.pull.Closed && p.Closed && !ours {
		if p.Merged {
			s.happened("merged", Activity{Key: key})
		} else {
			s.happened("closed", Activity{Key: key})
		}
	}
}

func (s *State) noteAsking(e Event, was glimpse) {
	if e.Request != nil { // a local model, which somebody started
		s.happened("asked", Activity{Key: was.key, Who: e.Request.Reviewer})
	}
	d := e.Delivery
	if d == nil {
		return
	}
	who := s.commands[d.Handoff].Reviewer
	switch sent := was.asked != nil && (was.asked.Status == "posted" || was.asked.Status == "adopted"); {
	case sent:
	case d.Status == "posted" || d.Status == "adopted":
		s.happened("asked", Activity{Key: was.key, Who: who})
	case d.Status == "uncertain" && was.asked == nil:
		s.happened("ask_failed", Activity{Key: was.key, Who: who, Note: d.Status})
	case d.Status == "blocked" && (d.RetryAt == nil || d.RetryAt.After(s.Now.Add(time.Minute))) && !s.justFailed(was.key, who):
		s.happened("ask_failed", Activity{Key: was.key, Who: who, Bad: true})
	}
}

// justFailed keeps one obstacle from filling the list with every try.
func (s *State) justFailed(key, who string) bool {
	for _, a := range slices.Backward(s.activity) {
		if a.Key == key && (a.Kind == "pushed" || a.Kind == "fixed") {
			return false // that was another commit
		}
		if a.Key == key && a.Who == who {
			return a.Kind == "ask_failed" && a.Bad
		}
	}
	return false
}

func (s *State) noteAnswers(j *Job, was glimpse) {
	round := j.Rounds[j.Pull.Head]
	if round == nil {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(round.attempts)) {
		a, old := round.attempts[name], was.answers[name]
		target := j.Pull.Target
		switch {
		case !a.current.answered.IsZero() && (old.answered.IsZero() && s.isNews(was.key, name, a.current.answered) ||
			!old.answered.IsZero() && old.result != a.current.result): // it can file more after it had found nothing
			n := 0
			if a.current.result == "findings" {
				n = j.foundSince(Request{target, name}, a.current.answered)
			}
			s.happened("answered", Activity{Key: was.key, Who: name, N: n, Of: a.current.answered})
		case a.current.result == "failed" && old.result != "failed":
			s.happened("answered", Activity{Key: was.key, Who: name, Bad: true})
		}
	}
}

// isNews reports an answer from after the last one that was told. GitHub can
// leave one out of a read and show it again in the next, and an old commit can
// come back.
func (s *State) isNews(key, who string, answered time.Time) bool {
	for _, a := range slices.Backward(s.activity) {
		if a.Key == key && a.Who == who && a.Kind == "answered" {
			return answered.After(a.Of)
		}
	}
	return true
}

// foundSince counts what a reviewer filed from one answer on.
func (j *Job) foundSince(req Request, answered time.Time) int {
	found := map[string]bool{}
	for _, h := range j.History {
		if h.Request == req && !h.Unbound && !h.Observed.Before(answered) {
			for _, f := range h.Findings {
				found[f.ID] = true
			}
		}
	}
	return len(found)
}

func (s *State) noteWork(j *Job, was glimpse) {
	w := j.Work
	if w == nil {
		return
	}
	before := was.work
	if before.Receipt != w.Receipt {
		before = Work{}
		s.happened("claimed", Activity{Key: was.key, Who: w.Agent, Note: w.Who()})
	}
	ended := func(w Work) bool {
		return w.Receipt != 0 && !w.Pushed && (w.Acknowledged || w.terminal() && w.Commit == "")
	}
	switch {
	case w.Pushed && !before.Pushed:
		s.happened("fixed", Activity{Key: was.key, Who: w.Agent, Note: w.Who()})
	case ended(*w) && !ended(before):
		s.happened("claim_ended", Activity{Key: was.key, Who: w.Agent, Note: w.Who(), Bad: w.Phase != "finished"})
	}
}

func (s *State) noteSteering(e Event, j *Job, was glimpse) {
	who := ""
	if e.PRCommand != nil {
		who = e.PRCommand.Author
	}
	switch {
	case e.Hold != nil && e.Hold.ReconciledV2:
	case was.hold == "" && j.Hold != "" && who != "":
		s.happened("paused", Activity{Key: was.key, Who: who})
	case was.hold == "" && j.Hold != "":
		s.happened("paused", Activity{Key: was.key, Note: j.Hold})
	case was.hold != "" && j.Hold == "":
		s.happened("resumed", Activity{Key: was.key, Who: who})
	}
	if e.Cancel != nil || e.PRCommand != nil {
		switch now := j.Rounds[j.Pull.Head].isCancelled(); {
		case now && !was.cancelled:
			s.happened("cancelled", Activity{Key: was.key, Who: who})
		case !now && was.cancelled:
			s.happened("restarted", Activity{Key: was.key, Who: who})
		}
	}
	if e.Prioritize != nil || e.PRCommand != nil && e.PRCommand.Refused == "" && e.PRCommand.Name == CommandReview {
		s.happened("prioritized", Activity{Key: was.key, Who: who})
	}
	if e.Resolve != nil {
		// A person can dismiss several with one press.
		if n := len(s.activity) - 1; n >= 0 && s.activity[n].Kind == "dismissed" && s.activity[n].Key == was.key && s.Now.Before(s.activity[n].At.Add(time.Minute)) {
			last := s.activity[n]
			s.activity = s.activity[:n]
			s.happened("dismissed", Activity{Key: was.key, N: last.N + 1})
		} else {
			s.happened("dismissed", Activity{Key: was.key, N: 1, Note: was.finding})
		}
	}
	if m := j.merge; m != nil && m.Status != "" && (m.Receipt != was.merge.Receipt || m.Status != was.merge.Status) {
		a := Activity{Key: was.key, Note: "crq"}
		switch {
		case m.Request == "": // GitHub's answer was lost, so it may have been anybody
			a.Note = ""
		case m.Person:
			a.Note = "person"
		}
		switch m.Status {
		case MergeMerged:
			s.happened("merged", a)
		case MergeBlocked:
			a.Bad = true
			s.happened("merge_failed", a)
		}
	}
}

func (s *State) noteSetting(e Event, was glimpse) {
	changed := func(a Activity) { s.happened("settings", a) }
	switch {
	case was.ids:
	case e.Repo != nil && e.Repo.Removed:
		if !was.repo.Removed {
			changed(Activity{Repo: e.Repo.Repo, Note: "removed"})
		}
	case e.Repo != nil && (!was.known || was.repo.Removed) && e.Repo.Repo != Everywhere:
		changed(Activity{Repo: e.Repo.Repo, Note: "added"})
	case e.Repo != nil:
		changed(Activity{Repo: e.Repo.Repo, Note: "options"})
	case e.Rename != nil:
		changed(Activity{Repo: e.Rename.To, Who: e.Rename.From, Note: "renamed"})
	case e.ReviewerEdit != nil && was.known: // crq adds the ones it learns to know
		changed(Activity{Who: e.ReviewerEdit.Name, Note: "reviewer"})
	case e.Filters != nil:
		changed(Activity{Note: "filters"})
	case e.RuleEdit != nil:
		s.noteRule(*e.RuleEdit, was)
	}
}

func (s *State) noteRule(edit RuleEdit, was glimpse) {
	now := was.rule
	if now.Reviewers = nil; edit.Set != nil {
		now = *edit.Set
	}
	a, what := Activity{Repo: now.Scope.Repo, Note: "rule", Who: edit.ID}, "settings"
	if edit.Set == nil {
		a.Note = "rule_removed"
	}
	if edit.ID == ReviewersRuleID(now.Scope.Repo) {
		a.Note, a.Who = "reviewers", ""
	}
	if prs := now.Scope.PRs; len(prs) == 1 && now.Scope.Repo != "" {
		a.Key, a.Repo = Key(now.Scope.Repo, prs[0]), ""
		if j := s.Jobs[a.Key]; edit.Set == nil && (j == nil || j.Pull.Closed) {
			return // it is of no use any more
		}
		if edit.ID == WithoutRuleID(now.Scope.Repo, prs[0]) {
			for _, name := range slices.Sorted(maps.Keys(s.Policy.Reviewers)) {
				_, left := now.Reviewers[name]
				if _, before := was.rule.Reviewers[name]; left != before {
					a.Who, a.Note = name, "without"
					if before {
						a.Note = "with"
					}
					s.happened(what, a)
				}
			}
			return
		}
	}
	s.happened(what, a)
}

// Says is the sentence for a, and its level: ok, warn, bad, or empty where it
// is neither good nor bad.
func (a Activity) Says() (text, level string) {
	who := ReviewerTitle(a.Who)
	by := func(text string) string {
		if a.Who != "" {
			return text + " by " + a.Who
		}
		return text
	}
	switch a.Kind {
	case "opened":
		switch a.Note {
		case "found":
			return "crq began to follow it", ""
		case "again":
			return "Reopened", ""
		}
		return by("Opened"), ""
	case "pushed":
		return "New commit " + a.Note, ""
	case "asked":
		return "Asked " + who, ""
	case "ask_failed":
		if a.Bad {
			return who + " could not be asked", "bad"
		}
		return "Asked " + who + ", but GitHub has not confirmed it", "warn"
	case "answered":
		switch {
		case a.Bad:
			return who + " failed to review it", "bad"
		case a.N == 0:
			return who + " found nothing", "ok"
		}
		return who + " filed " + count(a.N, "finding"), "warn"
	case "limited":
		return who + " has no allowance left for now", "warn"
	case "account_out":
		return fmt.Sprintf("%s cannot review for %s, its account is out", who, a.Note), "warn"
	case "account_back":
		return fmt.Sprintf("%s can review for %s again", who, a.Note), "ok"
	case "claimed":
		return a.Note + " started a fix", ""
	case "fixed":
		return a.Note + " pushed a fix", "ok"
	case "claim_ended":
		if a.Bad {
			return a.Note + " stopped without a fix", "warn"
		}
		return a.Note + " is done, without a new commit", ""
	case "paused":
		if a.Note != "" {
			return "Paused: " + a.Note, ""
		}
		return by("Paused"), ""
	case "resumed":
		return by("Resumed"), ""
	case "cancelled":
		return by("Review round cancelled"), ""
	case "restarted":
		return by("Review round restarted"), ""
	case "prioritized":
		return by("Moved to the front"), ""
	case "thread_resolved":
		return "Resolved after its fix, " + who + " does not report it any more: " + a.Note, "ok"
	case "dismissed":
		if a.N == 1 && a.Note != "" {
			return "Dismissed a finding: " + a.Note, ""
		}
		return "Dismissed " + count(a.N, "finding"), ""
	case "merged":
		switch a.Note {
		case "crq":
			return "Merged by crq", "ok"
		case "person":
			return "Merged from the dashboard", "ok"
		}
		return "Merged", "ok"
	case "merge_failed":
		return "GitHub did not merge it", "bad"
	case "closed":
		return "Closed without a merge", ""
	}
	return a.settings(), ""
}

func (a Activity) settings() string {
	place := a.Repo
	if owner, all := strings.CutSuffix(place, "/*"); all {
		place = "every repository of " + owner
	} else if place == "" || place == Everywhere {
		place = "every repository"
	}
	switch a.Note {
	case "added":
		return "Added " + place
	case "removed":
		return "Removed " + place
	case "renamed":
		return a.Who + " is called " + a.Repo + " now"
	case "options":
		return "Changed the options for " + place
	case "reviewers":
		return "Changed who reviews " + place
	case "reviewer":
		return "Changed how " + ReviewerTitle(a.Who) + " is asked"
	case "filters":
		return "Changed which pull requests are left out"
	case "without":
		return "Goes on without " + ReviewerTitle(a.Who)
	case "with":
		return "Waits for " + ReviewerTitle(a.Who) + " again"
	case "rule_removed":
		return "Removed the rule " + a.Who
	}
	return "Changed the rule " + a.Who
}
