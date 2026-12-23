package v3

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// A journal that owns its settings: Codex and CodeRabbit required on o/r,
// a second repository, and a bot v2 never knew.
func nativeJournal(t *testing.T) (*journal, Pull) {
	t.Helper()
	_, p := dispatchFixture()
	window := Duration(30 * time.Minute)
	policy := Policy{Reviewers: map[string]Reviewer{
		"rabbit": {Login: "rabbit[bot]", Command: "@rabbit review", Slots: 1, Interval: Duration(time.Minute), Lease: Duration(15 * time.Minute)},
		"codex":  {Login: "codex[bot]", Command: "@codex review"},
		"cubic":  {Login: "cubic[bot]", Command: "@cubic review"},
		"local":  {Model: "gpt"},
	}, Rules: []Rule{{ID: "all", Reviewers: map[string]Selection{"codex": gate}, Deadline: &window}}}
	j := &journal{t: t, s: New()}
	j.record(Event{Policy: &policy}, Event{Repo: &RepoRecord{Repo: "o/r"}}, Event{Repo: &RepoRecord{Repo: "o/two"}},
		Event{Pull: &p, Snapshot: true})
	return j, p
}

func set(r Rule) Event { return Event{RuleEdit: &RuleEdit{ID: r.ID, Set: &r}} }

func (j *journal) refuses(e Event, reason string) {
	j.t.Helper()
	e.At, e.Version = j.s.Now.Add(time.Second), JournalVersion
	if err := j.s.Check(e); err == nil || !strings.Contains(err.Error(), reason) {
		j.t.Fatalf("expected %q, got %v", reason, err)
	}
}

func modes(d Decision) string {
	var out []string
	for _, r := range d.Reviewers {
		out = append(out, r.Name+":"+r.Mode)
	}
	return strings.Join(out, " ")
}

func TestNarrowerRulesWinWhateverTheirAge(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(
		set(Rule{ID: "these", Scope: Scope{Repo: "o/r", PRs: []int{1}}, Reviewers: map[string]Selection{"cubic": gate}}),
		set(Rule{ID: "own-docs", Scope: Scope{Repo: "o/two", Label: "docs"}, Reviewers: map[string]Selection{"cubic": gate}}),
		set(Rule{ID: "docs", Scope: Scope{Label: "docs"}, Reviewers: map[string]Selection{"rabbit": {Mode: "off"}, "cubic": {Mode: "off"}}}),
		set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate, "cubic": {Mode: "optional"}}}),
	)
	docs := p
	docs.PR, docs.Labels = 2, []string{"Docs"}
	other := p
	other.Repo, other.PR, other.HeadRepo = "o/two", 3, "o/two"
	own := other
	own.PR, own.Labels = 4, []string{"docs"}
	j.record(Event{Pull: &own, Snapshot: true}, Event{Pull: &docs, Snapshot: true}, Event{Pull: &other, Snapshot: true})
	for _, s := range j.both() {
		for _, tc := range []struct {
			pull Pull
			want string
		}{
			{p, "codex:required cubic:required rabbit:required"},
			{docs, "codex:required"},
			{other, "codex:required"},
			{own, "codex:required cubic:required"},
		} {
			d, err := s.Why(tc.pull.Repo, tc.pull.PR, s.Now)
			if err != nil || modes(d) != tc.want {
				t.Fatalf("%s: got %q, want %q (%v)", tc.pull.Key(), modes(d), tc.want, err)
			}
		}
		var order []string
		for _, r := range s.Policy.Rules {
			order = append(order, r.ID)
		}
		if !slices.Equal(order, []string{"all", "repo", "docs", "own-docs", "these"}) {
			t.Fatal("rules are not in order of scope", order)
		}
	}
}

func TestExtraSelectorMakesARuleNarrower(t *testing.T) {
	branch := Rule{ID: "branch", Scope: Scope{Repo: "o/r", Label: "docs", Branch: "main"}, Reviewers: map[string]Selection{"cubic": gate}}
	label := Rule{ID: "label", Scope: Scope{Repo: "o/r", Label: "docs"}, Reviewers: map[string]Selection{"cubic": {Mode: "off"}}}
	one := Rule{ID: "one", Scope: Scope{Repo: "o/r", PRs: []int{1}}, OnePass: new(bool)}
	some := Rule{ID: "some", Scope: Scope{Repo: "o/r", PRs: []int{1, 2}}, OnePass: new(bool)}
	twice := Rule{ID: "twice", Scope: Scope{Repo: "o/r", PRs: []int{1, 1}, Branch: "main"}, OnePass: new(bool)}
	for _, rules := range [][]Rule{{branch, label, twice, one, some}, {some, one, twice, label, branch}} {
		j, _ := nativeJournal(t)
		var order []string
		for _, r := range rules {
			j.record(set(r))
		}
		for _, r := range j.s.Policy.Rules {
			order = append(order, r.ID)
		}
		if !slices.Equal(order, []string{"all", "label", "branch", "some", "one", "twice"}) {
			t.Fatal("the narrower rule does not win", order)
		}
	}
}

func TestReviewersCanTakeTurns(t *testing.T) {
	j, p := nativeJournal(t)
	last := gate
	last.Stage = 1
	j.record(set(Rule{ID: "order", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": gate, "codex": last}}))
	if j.s.NextCommand("cubic", j.s.Now) == nil || j.s.NextCommand("codex", j.s.Now) != nil {
		t.Fatal("the second reviewer did not wait for the first")
	}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "cubic"}, Result: "clean", Observed: j.s.Now}}})
	for _, s := range j.both() {
		if s.NextCommand("codex", s.Now) == nil {
			t.Fatal("the second reviewer was not asked after the first finished")
		}
	}
}

func TestRuleEditsStayInTheirRepository(t *testing.T) {
	j, p := nativeJournal(t)
	finding := Review{Request: Request{p.Target, "codex"}, Result: "findings", Observed: base, Findings: []Finding{{ID: "thread:x", Title: "bug"}}}
	p.Threads = map[string]bool{"thread:x": false}
	other := p
	other.Repo, other.HeadRepo = "o/two", "o/two"
	elsewhere := finding
	elsewhere.Repo = "o/two"
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{finding}}, Event{Pull: &other, Snapshot: true, Reviews: []Review{elsewhere}},
		Event{Work: &WorkEvent{Target: p.Target, Action: "claim", Host: "mac", Runner: "manual"}},
		Event{Repo: &RepoRecord{Repo: "o/two", Options: Options{Autofix: new(true)}}})
	two := j.s.PolicyFor("o/two")
	j.record(set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": {Mode: "optional"}}}))
	for _, s := range j.both() {
		if s.PolicyFor("o/two") != two || s.PolicyFor("o/r") == two {
			t.Fatal("a rule for one repository changed another's policy")
		}
		if w := s.Jobs[p.Key()].Work; w.PolicyRevision != s.PolicyFor("o/r") {
			t.Fatal("a rule change orphaned an open manual fix")
		}
	}
	// Nobody rechecks the rules for an unattended worker, so its
	// repository waits. The other one does not.
	j.record(Event{Work: &WorkEvent{Target: other.Target, Action: "claim", Host: "mac", Runner: "codex"}})
	edit := Rule{ID: "two", Scope: Scope{Repo: "o/two"}, Reviewers: map[string]Selection{"cubic": {Mode: "optional"}}}
	j.refuses(set(edit), "settle work receipt")
	everywhere := edit
	everywhere.Scope = Scope{Label: "docs"}
	j.refuses(set(everywhere), "settle work receipt")
	edit.Scope.Repo = "o/r"
	j.record(set(edit))
}

func TestOwnedRepositories(t *testing.T) {
	j, p := nativeJournal(t)
	req := Request{p.Target, "codex"}
	if j.s.NextCommand("codex", j.s.Now) == nil {
		t.Fatal("an owned repository is not asked for reviews")
	}
	j.refuses(Event{Repo: &RepoRecord{Repo: "o/r", Removed: true}}, "needs a reason")
	j.refuses(Event{Repo: &RepoRecord{Repo: "o/new", Removed: true, Reason: "gone"}}, "not in the queue")
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Removed: true, Reason: "archived"}})
	for _, s := range j.both() {
		if s.Owns("o/r") || s.NextCommand("codex", s.Now) != nil || len(s.Repos()) != 1 {
			t.Fatal("a removed repository is still asked for reviews")
		}
	}
	j.refuses(Event{Reserve: &req}, "no longer eligible")
	j.refuses(Event{Pull: &p, Snapshot: true}, "in-scope")
	j.record(Event{Repo: &RepoRecord{Repo: "o/r"}})
	if j.s.NextCommand("codex", j.s.Now) == nil {
		t.Fatal("a repository that came back is not asked for reviews")
	}
}

func TestOldJournalsKeepTheirSettings(t *testing.T) {
	m, _ := accountFixture(gate, gate)
	j := &journal{t: t, s: New()}
	j.record(Event{Import: &m})
	repo := Event{Repo: &RepoRecord{Repo: "o/r"}}
	j.refuses(repo, "migrate it")
	repo.At, repo.Version = base, 20
	if err := New().Check(repo); err == nil {
		t.Fatal("version 20 has no settings")
	}
}

// A sent request holds a limited reviewer's only slot until its lease ends,
// and the next one waits for the interval as well.
func TestLimitedReviewerSlots(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate}}))
	second := p
	second.PR = 2
	j.record(Event{Pull: &second, Snapshot: true})
	req := Request{p.Target, "rabbit"}
	j.record(Event{Reserve: &req})
	sent := j.s.Now
	j.record(Event{Delivery: &Delivery{Status: "posted", Handoff: j.s.Seq, CommentID: 5, CreatedAt: sent, Actor: "me"}})
	for _, s := range j.both() {
		if s.NextCommand("rabbit", sent.Add(14*time.Minute)) != nil {
			t.Fatal("sent a second request while the slot was taken")
		}
		if next := s.NextCommand("rabbit", sent.Add(16*time.Minute)); next == nil || next.PR != 2 {
			t.Fatal("the slot was never returned", next)
		}
	}
}

func TestRoundStartsWhenSomeoneCanReview(t *testing.T) {
	j, p := nativeJournal(t)
	off := map[string]Selection{"codex": {Mode: "off"}, "rabbit": gate}
	j.record(set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: off}))
	until := j.s.Now.Add(time.Hour)
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "rabbit"}, Unbound: true, Result: "retry", Observed: j.s.Now, RetryAt: &until, Notice: "limit"}}})
	next := p
	next.PR = 2
	j.record(Event{Pull: &next, Snapshot: true})
	for _, s := range j.both() {
		d := why(t, s, next.Target, until.Add(29*time.Minute), "review")
		if d.Deadline == nil || !d.Deadline.Equal(until.Add(30*time.Minute)) {
			t.Fatal("the response window ran while nobody could be asked", d.Deadline)
		}
	}
}

func TestJournalKeepsReviewerAccounts(t *testing.T) {
	j, p := nativeJournal(t)
	two := p
	two.Repo, two.HeadRepo = "o/two", "o/two"
	notice := func(p Pull, at time.Time) Event {
		return Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "cubic"}, Unbound: true, Result: "notice", Notice: "out of credits", AccountOut: true, Observed: at}}}
	}
	clean := func(p Pull, at time.Time) Event {
		return Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "cubic"}, Result: "clean", Observed: at}}}
	}
	window := Duration(5 * time.Hour)
	j.record(set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": gate}, Deadline: &window}))
	j.at = time.Hour
	at := func(m int) time.Time { return base.Add(time.Duration(m) * time.Minute) }
	j.record(clean(two, at(10)), notice(p, at(5)))
	if len(j.s.Outages()) != 0 {
		t.Fatal("an old notice read after a newer answer marked a working account out")
	}
	j.record(notice(p, at(20)))
	for _, s := range j.both() {
		d, _ := s.Why("o/r", 1, s.Now)
		if g := reviewer(d, "cubic"); g.Status != "waived" || g.Account.Evidence != "o/r#1" || s.NextCommand("cubic", s.Now) != nil {
			t.Fatalf("an account that is out still gates: %+v", g)
		}
	}
	j.record(clean(two, at(30)), notice(p, at(20)))
	for _, s := range j.both() {
		if len(s.Outages()) != 0 || !s.AccountBack("cubic", "o/r").Equal(at(30)) || s.NextCommand("cubic", s.Now) == nil {
			t.Fatal("an answer elsewhere did not bring the account back")
		}
	}
}

func TestLocalModelsReviewOnALiveWriter(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"local": gate}}))
	ask := func(name string) Event {
		return Event{Request: &Request{p.Target, name}, RequestID: name + "-1", ReviewBase: p.BaseHead}
	}
	unpinned := ask("local")
	unpinned.ReviewBase = ""
	j.refuses(unpinned, "comparison base")
	answer := Review{Request: Request{p.Target, "local"}, Result: "clean", Observed: j.s.Now}
	j.refuses(Event{Request: &Request{p.Target, "codex"}}, "itself")
	j.refuses(Event{Review: &answer}, "authenticated")
	j.record(ask("local"))
	answer.Handoff, answer.Observed = j.s.Seq, j.s.Now
	j.record(Event{Review: &answer})
	forged := answer
	forged.Reviewer = "codex"
	j.refuses(Event{Review: &forged}, "authenticated")
	for _, s := range j.both() {
		if d, _ := s.Why("o/r", 1, s.Now); reviewer(d, "local").Status != "clean" || reviewer(d, "codex").Status != "ready" {
			t.Fatal("the local review did not count", d.Reviewers)
		}
	}
}

// The order in which pull requests happen to be read cannot decide.
func TestAccountStatusIgnoresReadingOrder(t *testing.T) {
	at := func(m int) time.Time { return base.Add(time.Duration(m) * time.Minute) }
	for _, order := range [][]int{{10, 30, -20}, {10, -20, 30}, {30, 10, -20}, {30, -20, 10}, {-20, 10, 30}, {-20, 30, 10}} {
		j, p := nativeJournal(t)
		j.at = time.Hour
		for i, m := range order {
			pull := p
			pull.PR = i + 1
			r := Review{Request: Request{pull.Target, "cubic"}, Unbound: true, Result: "notice", Notice: "out of credits", AccountOut: true, Observed: at(max(m, -m))}
			if m < 0 {
				r = Review{Request: r.Request, Result: "clean", Observed: r.Observed}
			}
			j.record(Event{Pull: &pull, Snapshot: true, Reviews: []Review{r}})
		}
		if j.s.outage("cubic", "o/r") == nil {
			t.Fatalf("reading in the order %v lost the newest notice", order)
		}
	}
	for _, order := range [][]int{{30, -30}, {-30, 30}} {
		j, p := nativeJournal(t)
		asked := p
		asked.PR = 9
		req := Request{asked.Target, "cubic"}
		j.record(set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": gate}}),
			Event{Pull: &asked, Snapshot: true}, Event{Prioritize: &asked.Target}, Event{Reserve: &req})
		j.record(Event{Delivery: &Delivery{Status: "posted", Handoff: j.s.Seq, CommentID: 5, CreatedAt: j.s.Now, Actor: "me"}})
		j.at = time.Hour
		for i, m := range order {
			pull := p
			pull.PR = i + 1
			r := Review{Request: Request{pull.Target, "cubic"}, Result: "clean", Observed: at(30)}
			if m > 0 {
				r.Unbound, r.Result, r.Notice, r.AccountOut = true, "notice", "out of credits", true
			}
			j.record(Event{Pull: &pull, Snapshot: true, Reviews: []Review{r}})
		}
		if j.s.outage("cubic", "o/r") != nil {
			t.Fatalf("reading in the order %v decided a tie", order)
		}
		if a := j.s.Jobs[asked.Key()].Rounds[asked.Head].attempts["cubic"]; a.requested.IsZero() {
			t.Fatalf("reading in the order %v forgot a request that was already sent", order)
		}
	}
}

func TestManualVerdictsNeverReachALiveWriter(t *testing.T) {
	_, p := nativeJournal(t)
	j := &journal{t: t, s: New()}
	policy := Policy{Reviewers: map[string]Reviewer{"codex": {Login: "codex[bot]", Command: "@codex review"}}, Rules: []Rule{{ID: "all", Reviewers: map[string]Selection{"codex": gate}}}}
	j.record(Event{Policy: &policy}, Event{Pull: &p}, Event{Review: &Review{Request: Request{p.Target, "codex"}, Result: "clean", Observed: base}})
	j.refuses(Event{Repo: &RepoRecord{Repo: "o/r"}}, "start a new journal")
}

func TestRoundWaitsForItsFirstStage(t *testing.T) {
	j, p := nativeJournal(t)
	last := gate
	last.Stage = 1
	j.record(set(Rule{ID: "order", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate, "codex": last}}))
	until := j.s.Now.Add(time.Hour)
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "rabbit"}, Unbound: true, Result: "retry", Observed: j.s.Now, RetryAt: &until, Notice: "limit"}}})
	next := p
	next.PR = 2
	j.record(Event{Pull: &next, Snapshot: true})
	d := why(t, j.s, next.Target, until.Add(29*time.Minute), "review")
	if reviewer(d, "rabbit").Status != "ready" || d.Deadline == nil || !d.Deadline.Equal(until.Add(30*time.Minute)) {
		t.Fatal("a later stage spent the window of a reviewer nobody could ask", d.Deadline, d.Reviewers)
	}
}

func TestRoundWaitsForAFreeSlot(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": {Mode: "off"}, "rabbit": gate}}))
	req := Request{p.Target, "rabbit"}
	j.record(Event{Reserve: &req})
	sent := j.s.Now
	j.record(Event{Delivery: &Delivery{Status: "posted", Handoff: j.s.Seq, CommentID: 5, CreatedAt: sent, Actor: "me"}})
	next := p
	next.PR = 2
	j.record(Event{Pull: &next, Snapshot: true})
	d := why(t, j.s, next.Target, sent.Add(20*time.Minute), "review")
	if d.Deadline == nil || d.Deadline.Before(sent.Add(45*time.Minute)) {
		t.Fatal("waiting for a slot used up the response window", d.Deadline)
	}
}

// Nobody answers, so each pull request gets the slot when the last lease ends.
func TestEveryPullGetsItsTurnForASlot(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": {Mode: "off"}, "rabbit": gate}}))
	for pr := 2; pr <= 5; pr++ {
		next := p
		next.PR = pr
		j.record(Event{Pull: &next, Snapshot: true})
	}
	for turn, now := 1, j.s.Now; turn <= 5; turn++ {
		c := j.s.NextCommand("rabbit", now)
		if c == nil {
			t.Fatalf("pull request %d never got a turn", turn)
		}
		j.record(Event{Reserve: &c.Request})
		sent := j.s.Now
		j.record(Event{Delivery: &Delivery{Status: "posted", Handoff: j.s.Seq, CommentID: int64(turn), CreatedAt: sent, Actor: "me"}})
		d := why(t, j.s, c.Target, j.s.Now, "wait")
		if due := reviewer(d, "rabbit").Deadline; due == nil || !due.Equal(sent.Add(30*time.Minute)) {
			t.Fatal("the response window does not run from the request", due, sent)
		}
		now = sent.Add(15 * time.Minute)
		j.at += 15 * time.Minute
	}
}

func TestLaterStageHasItsOwnWindow(t *testing.T) {
	j, p := nativeJournal(t)
	last := gate
	last.Stage = 1
	j.record(set(Rule{ID: "order", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": {Mode: "required"}, "cubic": last}}))
	req := Request{p.Target, "codex"}
	j.record(Event{Reserve: &req})
	sent := j.s.Now
	j.record(Event{Delivery: &Delivery{Status: "posted", Handoff: j.s.Seq, CommentID: 5, CreatedAt: sent, Actor: "me"}})
	// The first stage timing out ends the round, or cubic would wait forever.
	why(t, j.s, p.Target, sent.Add(30*time.Minute), "blocked")
	answered := sent.Add(29 * time.Minute)
	j.at = 29 * time.Minute
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: req, Result: "clean", Observed: answered}}})
	d := why(t, j.s, p.Target, sent.Add(40*time.Minute), "review")
	if due := reviewer(d, "cubic").Deadline; due == nil || !due.Equal(answered.Add(30*time.Minute)) {
		t.Fatal("the second stage did not get a window of its own", due)
	}
}

// The second stage opened when the first was skipped, and stays over.
func TestLateAnswerDoesNotReopenTheNextStage(t *testing.T) {
	j, p := nativeJournal(t)
	five := Duration(5 * time.Minute)
	last := gate
	last.Stage = 1
	j.record(set(Rule{ID: "order", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": {Mode: "required"}, "cubic": last}, Deadline: &five}),
		set(Rule{ID: "skip", Scope: Scope{Repo: "o/r"}, Deadline: &five, DeadlineFor: "codex", OnTimeout: TimeoutSkip}))
	start := j.s.Jobs[p.Key()].Rounds[p.Head].Started
	why(t, j.s, p.Target, start.Add(6*time.Minute), "review")
	why(t, j.s, p.Target, start.Add(11*time.Minute), "blocked")
	j.at = 12 * time.Minute
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: start.Add(12 * time.Minute)}}})
	if d := why(t, j.s, p.Target, start.Add(13*time.Minute), "blocked"); reviewer(d, "codex").Status != "clean" {
		t.Fatal("lost the late answer", d.Reviewers)
	}
}

func TestReopenedPullKeepsItsPauses(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": {Mode: "off"}, "rabbit": gate}}))
	start := j.s.Jobs[p.Key()].Rounds[p.Head].Started
	j.s.busy["rabbit"] = []span{{start.Add(time.Minute), start.Add(16 * time.Minute)}}
	j.at = 35 * time.Minute
	clean := []Review{{Request: Request{p.Target, "rabbit"}, Result: "clean", Observed: start.Add(35 * time.Minute)}}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: clean})
	why(t, j.s, p.Target, j.s.Now, "done")
	closed := p
	closed.Closed = true
	j.record(Event{Pull: &closed, Snapshot: true, Reviews: clean})
	for range 150 {
		j.at += time.Hour
		j.s.Until["rabbit"] = base.Add(j.at + 10*time.Minute)
		j.record(set(Rule{ID: "noise", Scope: Scope{Repo: "o/two"}, OnePass: new(bool)}))
	}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: clean})
	why(t, j.s, p.Target, j.s.Now, "done")
	j.at += 60 * 24 * time.Hour
	j.s.Until["rabbit"] = base.Add(j.at + 10*time.Minute)
	closed.Closed = true
	j.record(Event{Pull: &closed, Snapshot: true, Reviews: clean})
	if n := len(j.s.busy["rabbit"]); n != 1 {
		t.Fatal("old spans are never dropped", n)
	}
}

func TestOneTimeoutLeavesTheOthersTheirWindow(t *testing.T) {
	j, p := nativeJournal(t)
	j.s.Until["rabbit"] = j.s.Now.Add(time.Hour)
	j.record(set(Rule{ID: "both", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": {Mode: "required"}, "rabbit": gate}}))
	why(t, j.s, p.Target, j.s.Now.Add(40*time.Minute), "wait")
	why(t, j.s, p.Target, j.s.Now.Add(70*time.Minute), "review")
	why(t, j.s, p.Target, j.s.Now.Add(2*time.Hour), "blocked")
}

// ask reserves and posts name's command on p, and returns when.
func (j *journal) ask(p Pull, name string) time.Time {
	j.t.Helper()
	j.record(Event{Reserve: &Request{p.Target, name}})
	sent := j.s.Now
	j.record(Event{Delivery: &Delivery{Status: "posted", Handoff: j.s.Seq, CommentID: int64(1000 + j.s.Seq), CreatedAt: sent, Actor: "me"}})
	return sent
}

// limit reports that name's allowance is used up, as a refusal would.
func (j *journal) limit(name string, until time.Time) {
	j.s.extendCooldown(name, until)
	j.s.noteBusy()
}

func (j *journal) edit(name string, change func(*Reviewer)) {
	j.t.Helper()
	r := j.s.Policy.Reviewers[name]
	change(&r)
	j.record(Event{ReviewerEdit: &ReviewerEdit{Name: name, Set: r}})
}

// A window that ended stays ended, whatever the reviewer does elsewhere.
func TestSkippedReviewerIsNotAskedLater(t *testing.T) {
	j, p := nativeJournal(t)
	window := Duration(30 * time.Minute)
	j.record(set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate}}),
		set(Rule{ID: "skip", Scope: Scope{Repo: "o/r"}, Deadline: &window, DeadlineFor: "rabbit", OnTimeout: TimeoutSkip}))
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: j.s.Now}}})
	other := p
	other.PR = 2
	j.at = 40 * time.Minute
	j.record(Event{Pull: &other, Snapshot: true})
	why(t, j.s, p.Target, j.s.Now, "done")
	sent := j.ask(other, "rabbit")
	for _, after := range []time.Duration{time.Minute, 16 * time.Minute, time.Hour} {
		why(t, j.s, p.Target, sent.Add(after), "done")
	}
}

// "Skip CodeRabbit after 3 hours" means three hours, however long the queue.
func TestSkipDeadlineCountsTheQueue(t *testing.T) {
	j, p := nativeJournal(t)
	three := Duration(3 * time.Hour)
	j.limit("rabbit", j.s.Now.Add(time.Hour)) // known when the round begins
	j.record(set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate}}),
		set(Rule{ID: "skip", Scope: Scope{Repo: "o/r"}, Deadline: &three, DeadlineFor: "rabbit", OnTimeout: TimeoutSkip}))
	waiting := p
	waiting.PR = 50
	j.record(Event{Pull: &waiting, Snapshot: true, Reviews: []Review{{Request: Request{waiting.Target, "codex"}, Result: "clean", Observed: base}}})
	due := j.s.Jobs[waiting.Key()].Rounds[waiting.Head].Started.Add(3 * time.Hour)
	j.at = time.Hour
	for pr := 2; pr < 14; pr++ { // others keep the only slot busy
		next := p
		next.PR = pr
		j.record(Event{Pull: &next, Snapshot: true}, Event{Prioritize: &next.Target})
		j.ask(next, "rabbit")
		j.at += 16 * time.Minute
	}
	why(t, j.s, waiting.Target, due.Add(-time.Second), "wait")
	d := why(t, j.s, waiting.Target, due, "done")
	if r := reviewer(d, "rabbit"); r.Status != "skipped" || !r.Deadline.Equal(due) {
		t.Fatal("the queue moved a skip", r)
	}
}

func TestLaterStageStartsItsOwnSkip(t *testing.T) {
	j, p := nativeJournal(t)
	three, ack := Duration(3*time.Hour), Duration(6*time.Hour)
	last := gate
	last.Stage = 1
	j.record(set(Rule{ID: "order", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": gate, "rabbit": last}, Deadline: &ack}),
		set(Rule{ID: "skip", Scope: Scope{Repo: "o/r"}, Deadline: &three, DeadlineFor: "rabbit", OnTimeout: TimeoutSkip}))
	start := j.s.Jobs[p.Key()].Rounds[p.Head].Started
	j.at = time.Hour
	j.record(Event{Prioritize: &p.Target})
	j.limit("rabbit", start.Add(6*time.Hour)) // nobody can ask it in time
	j.at = 2 * time.Hour
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: start.Add(2 * time.Hour)}}})
	job := j.s.Jobs[p.Key()]
	due := start.Add(5 * time.Hour) // three hours after the first stage ended
	if at := reviewer(why(t, j.s, p.Target, due.Add(-time.Second), "wait"), "rabbit").Deadline; at == nil || !at.Equal(due) {
		t.Fatal("the skip does not count from its own stage", at, due)
	}
	// Every other check has to use the same deadline.
	if at := j.s.reviewDeadline(job, j.s.Policy.resolve(p, j.s.Now), "rabbit", ""); !at.Equal(due) {
		t.Fatal("two deadlines for one reviewer", at, due)
	}
	why(t, j.s, p.Target, due, "done")
	// Going out and coming back does not bring back a window that ended.
	j.at = 10 * time.Hour
	j.record(Event{Outage: &Outage{Reviewer: "rabbit", Owner: "o", Since: start.Add(10 * time.Hour), Manual: true, Means: "no credits"}})
	j.at = 11 * time.Hour
	j.record(Event{Outage: &Outage{Reviewer: "rabbit", Owner: "o", Back: start.Add(11 * time.Hour)}})
	why(t, j.s, p.Target, j.s.Now.Add(time.Minute), "done")
}

func TestCorrectedReviewerIsAskedAgain(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(Event{Reserve: &Request{p.Target, "codex"}})
	j.record(Event{Delivery: &Delivery{Status: "blocked", Handoff: j.s.Seq, Reason: "unknown request"}})
	if j.s.NextCommand("codex", j.s.Now) != nil {
		t.Fatal("repeats a request that was refused")
	}
	j.edit("codex", func(r *Reviewer) { r.Command = "@codex review please" })
	if j.s.NextCommand("codex", j.s.Now) == nil {
		t.Fatal("still refuses after the setting was corrected")
	}
}

func TestLostRequestGivesItsSlotBack(t *testing.T) {
	j, p := nativeJournal(t)
	forever := Duration(0)
	j.record(set(Rule{ID: "one", Scope: Scope{Repo: "o/r", PRs: []int{1}}, Reviewers: map[string]Selection{"codex": gate}, Deadline: &forever}),
		set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": gate}}))
	sent := j.ask(p, "codex")
	j.edit("codex", func(r *Reviewer) { r.Slots = 1 })
	next := p
	next.PR = 2
	j.record(Event{Pull: &next, Snapshot: true})
	why(t, j.s, next.Target, sent.Add(50*time.Minute), "wait")
	why(t, j.s, next.Target, sent.Add(70*time.Minute), "review")
	why(t, j.s, next.Target, sent.Add(48*time.Hour), "blocked")
}

func TestLowerLimitCountsWhatIsAlreadyOut(t *testing.T) {
	j, p := nativeJournal(t)
	j.edit("codex", func(r *Reviewer) { r.Slots, r.Lease = 2, Duration(time.Hour) })
	window := Duration(2 * time.Hour)
	j.record(set(Rule{ID: "slow", Scope: Scope{Repo: "o/r", PRs: []int{1}}, Deadline: &window}))
	sent := j.ask(p, "codex")
	j.edit("codex", func(r *Reviewer) { r.Slots = 1 })
	next := p
	next.PR = 2
	j.record(Event{Pull: &next, Snapshot: true})
	why(t, j.s, next.Target, sent.Add(61*time.Minute), "review")
}

func TestSlotLastsAsLongAsTheAnswerMayTake(t *testing.T) {
	j, p := nativeJournal(t)
	j.edit("codex", func(r *Reviewer) { r.Slots, r.Lease = 1, Duration(2*time.Hour) })
	next := p
	next.PR = 2
	req := Request{p.Target, "codex"}
	j.record(Event{Pull: &next, Snapshot: true}, Event{Reserve: &req})
	id := j.s.Seq
	j.at = 10 * time.Minute
	posted := j.s.Now.Add(10 * time.Minute)
	j.record(Event{Delivery: &Delivery{Status: "posted", Handoff: id, CommentID: 5, CreatedAt: posted, Actor: "me"}})
	if j.s.NextCommand("codex", posted.Add(29*time.Minute)) != nil {
		t.Fatal("gave the slot away while the first request could still be answered")
	}
	if c := j.s.NextCommand("codex", posted.Add(30*time.Minute)); c == nil || c.PR != 2 {
		t.Fatal("the slot was not free after the first request timed out", c)
	}
}

func TestMandatoryReviewerOutlastsOthers(t *testing.T) {
	short := Duration(5 * time.Minute)
	t.Run("a mandatory one times out first", func(t *testing.T) {
		j, p := nativeJournal(t)
		j.s.Until["rabbit"] = j.s.Now.Add(40 * time.Minute)
		j.record(set(Rule{ID: "both", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate}}))
		at := j.s.Now.Add(41 * time.Minute)
		why(t, j.s, p.Target, at, "review")
		if j.s.NextCommand("rabbit", at) == nil {
			t.Fatal("codex timing out stopped a request to rabbit")
		}
	})
	t.Run("over budget", func(t *testing.T) {
		j, p := nativeJournal(t)
		cents, limit := int64(100), int64(10)
		j.edit("cubic", func(r *Reviewer) { r.EstimateCents = &cents })
		j.record(set(Rule{ID: "both", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": gate, "codex": {Mode: "required"}}}),
			set(Rule{ID: "short", Scope: Scope{Repo: "o/r"}, Deadline: &short, DeadlineFor: "codex"}))
		zero := int64(0)
		j.edit("codex", func(r *Reviewer) { r.EstimateCents = &zero })
		j.record(set(Rule{ID: "cap", Scope: Scope{Repo: "o/r"}, BudgetCents: &limit}))
		why(t, j.s, p.Target, j.s.Now.Add(10*time.Minute), "blocked")
	})
	t.Run("a later stage started by itself", func(t *testing.T) {
		j, p := nativeJournal(t)
		last := gate
		last.Stage = 1
		j.record(set(Rule{ID: "order", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": gate, "cubic": last}}),
			set(Rule{ID: "short", Scope: Scope{Repo: "o/r"}, Deadline: &short, DeadlineFor: "cubic"}))
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "cubic"}, Result: "running", Observed: j.s.Now}}})
		at := j.s.Now.Add(10 * time.Minute)
		if why(t, j.s, p.Target, at, "review"); j.s.NextCommand("codex", at) == nil {
			t.Fatal("the later stage's window ran out before the first was asked")
		}
	})
}

func TestOptionalSelfStarterIsOnlyFollowedUp(t *testing.T) {
	j, p := nativeJournal(t)
	j.edit("cubic", func(r *Reviewer) { r.SelfStart = Duration(10 * time.Minute) })
	j.record(set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": {Mode: "optional"}}}))
	later := j.s.Now.Add(20 * time.Minute)
	if j.s.NextCommand("cubic", later) != nil {
		t.Fatal("asked an optional reviewer that never took part")
	}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "cubic"}, Result: "clean", Observed: j.s.Now}}})
	pushed := p
	pushed.Head = strings.Repeat("c", 40)
	j.record(Event{Pull: &pushed, Snapshot: true})
	for _, s := range j.both() {
		if s.NextCommand("cubic", s.Now.Add(time.Minute)) != nil || s.NextCommand("cubic", s.Now.Add(11*time.Minute)) == nil {
			t.Fatal("did not follow up on a reviewer that took part before")
		}
	}
}

func TestSelfStartIsNotPartOfTheWindow(t *testing.T) {
	j, p := nativeJournal(t)
	j.edit("codex", func(r *Reviewer) { r.SelfStart = Duration(time.Hour) })
	why(t, j.s, p.Target, j.s.Now.Add(50*time.Minute), "wait")
	why(t, j.s, p.Target, j.s.Now.Add(70*time.Minute), "review")
}

func TestReviewerMayStartByItself(t *testing.T) {
	j, p := nativeJournal(t)
	cubic := j.s.Policy.Reviewers["cubic"]
	cubic.SelfStart = Duration(10 * time.Minute)
	j.record(Event{ReviewerEdit: &ReviewerEdit{Name: "cubic", Set: cubic}},
		set(Rule{ID: "repo", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": gate}}))
	due := j.s.Jobs[p.Key()].Rounds[p.Head].Started.Add(10 * time.Minute)
	for _, s := range j.both() {
		if s.NextCommand("cubic", due.Add(-time.Second)) != nil || s.NextCommand("cubic", due) == nil {
			t.Fatal("a reviewer that starts by itself is not given its time, or never asked")
		}
	}
}

func TestSettingsWaitForWorkInProgress(t *testing.T) {
	j, p := nativeJournal(t)
	req := Request{p.Target, "codex"}
	j.record(Event{Reserve: &req})
	id := j.s.Seq
	j.refuses(Event{Repo: &RepoRecord{Repo: "o/r", Removed: true, Reason: "gone"}}, "settle unconfirmed")
	j.record(Event{Repo: &RepoRecord{Repo: "o/three"}})
	if j.s.CanDeliver(id, j.s.Now) != nil {
		t.Fatal("another repository stopped this request")
	}
	filters := Event{Filters: &Filters{SkipLabels: []string{"wip"}}}
	j.refuses(filters, "settle unconfirmed")
	j.refuses(Event{Outage: &Outage{Reviewer: "codex", Owner: "o", Since: j.s.Now, Manual: true, Means: "no credits"}}, "settle unconfirmed")
	later := j.s.Now.Add(time.Hour)
	j.record(Event{Delivery: &Delivery{Status: "blocked", Handoff: id, Reason: "try later", RetryAt: &later}}, filters)
	// A pull request a new filter may exclude has to be read again first.
	if j.s.NextCommand("codex", later.Add(time.Minute)) != nil {
		t.Fatal("sent a request that a new filter may exclude")
	}
}

func TestRenameMovesEverythingAtOnce(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", ID: 7, Options: Options{Autofix: new(true)}}},
		set(Rule{ID: ReviewersRuleID("o/r"), Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": gate}, Only: true}),
		set(Rule{ID: ReviewersRuleID("o/new"), Scope: Scope{Repo: "o/new"}, Reviewers: map[string]Selection{"rabbit": gate}, Only: true}),
		set(Rule{ID: "docs", Scope: Scope{Repo: "o/r", Label: "docs"}, OnePass: new(bool)}))
	j.refuses(Event{Rename: &Rename{From: "o/none", To: "o/new"}}, "a repository in the queue")
	id := RepoRecord{Repo: "o/two", ID: 8}
	before := j.s.PolicyFor("o/two")
	j.record(Event{Repo: &id}, Event{Rename: &Rename{From: "o/r", To: "o/new"}})
	moved := p
	moved.Repo, moved.HeadRepo = "o/new", "o/new"
	j.record(Event{Pull: &moved, Snapshot: true})
	for _, s := range j.both() {
		if s.Owns("o/r") || !s.Owns("o/new") || s.RepoWithID(7) != "o/new" || !s.mayAutofix("o/new") || s.PolicyFor("o/two") != before {
			t.Fatal("the rename lost settings or touched another repository", s.repos)
		}
		if s.Policy.ruleIndex(ReviewersRuleID("o/r")) >= 0 || s.Policy.Rules[s.Policy.ruleIndex("docs")].Scope.Repo != "o/new" {
			t.Fatal("rules stayed behind", s.Policy.Rules)
		}
		// Its own list was there first.
		if d := why(t, s, moved.Target, s.Now, "review"); modes(d) != "rabbit:required" {
			t.Fatal("wrong reviewers under the new name", modes(d))
		}
		if s.NextCommand("cubic", s.Now) != nil {
			t.Fatal("still asks about the old name")
		}
	}
	if d := why(t, j.s, moved.Target, j.s.Now, "review"); d.Pull.Repo != "o/new" {
		t.Fatal(d)
	}
	// What a person said about the new name wins, and the old one is free.
	j.record(Event{Repo: &RepoRecord{Repo: "o/gone"}}, Event{Repo: &RepoRecord{Repo: "o/gone", Removed: true, Reason: "no"}},
		Event{Rename: &Rename{From: "o/new", To: "o/gone"}})
	for _, s := range j.both() {
		if _, known := s.RepoSettings("o/new"); known || s.Owns("o/gone") || s.RepoWithID(7) != "o/gone" {
			t.Fatal("a rename brought back a removed repository, or lost track of it", s.repos)
		}
	}
}

func TestFollowedOwnerSurvivesASnapshot(t *testing.T) {
	j, _ := nativeJournal(t)
	j.record(Event{Repo: &RepoRecord{Repo: "o/*", Options: Options{Autofix: new(true)}}})
	for _, s := range j.both() {
		if owners := s.Owners(); len(owners) != 1 || !*owners[0].Autofix || len(s.Repos()) != 2 {
			t.Fatal("lost a followed owner", owners, s.Repos())
		}
	}
}

func TestRenameCarriesPullRequests(t *testing.T) {
	j, p := nativeJournal(t)
	hour := Duration(time.Hour)
	list := Rule{ID: ReviewersRuleID("o/r"), Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": gate}, Only: true, Deadline: &hour}
	j.record(set(list), set(Rule{ID: ReviewersRuleID("o/new"), Scope: Scope{Repo: "o/new"}, Reviewers: map[string]Selection{"codex": gate}, Only: true}))
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "cubic"}, Result: "clean", Observed: j.s.Now}}})
	next, held := p, p
	next.Head = strings.Repeat("c", 40)
	held.PR = 2
	j.record(Event{Pull: &next, Snapshot: true}, Event{Pull: &held, Snapshot: true}, Event{Hold: &Hold{Target: held.Target, Reason: "waiting for a design"}})
	j.ask(next, "cubic")
	id := j.s.commands[j.s.latestCommand[Request{next.Target, "cubic"}]].Outcome.CommentID
	j.record(Event{Rename: &Rename{From: "o/r", To: "o/mid"}}, Event{Rename: &Rename{From: "o/mid", To: "o/new"}},
		set(Rule{ID: "both", Scope: Scope{Repo: "o/new"}, Reviewers: map[string]Selection{"cubic": gate}}))
	next.Repo, next.HeadRepo, held.Repo, held.HeadRepo = "o/new", "o/new", "o/new", "o/new"
	// Another repository takes the old name, with a pull request 2 of its own.
	stranger := p
	stranger.PR = 2
	j.record(Event{Pull: &next, Snapshot: true}, Event{Pull: &held, Snapshot: true}, Event{Repo: &RepoRecord{Repo: "o/r"}}, Event{Pull: &stranger, Snapshot: true})
	for _, s := range j.both() {
		if s.CurrentRepo("o/mid") != "o/new" || s.CurrentRepo("o/r") != "o/r" || s.CurrentRepo("o/new") != "o/new" {
			t.Fatal("wrong current names", s.renames)
		}
		if d := why(t, s, stranger.Target, s.Now, "review"); d.Hold != "" || d.ReviewedHeads != 0 || s.prior(stranger.Key()).Head != "" {
			t.Fatal("a new repository inherited another one's history", d.Hold, d.ReviewedHeads)
		}
		if d, _ := s.Why("o/new", 2, s.Now); d.Hold != "waiting for a design" {
			t.Fatal("a rename lifted a hold", d.Action, d.Hold)
		}
		d := why(t, s, next.Target, s.Now, "review") // codex is still to be asked
		if r := reviewer(d, "cubic"); r.Status != "requested" || d.ReviewedHeads != 1 || s.NextCommand("cubic", s.Now) != nil || !s.AlreadyPosted(next.Key(), id) {
			t.Fatal("a rename forgot a request or a review", r.Status, d.ReviewedHeads)
		}
		if i := s.Policy.ruleIndex(ReviewersRuleID("o/new") + "-2"); i < 0 || s.Policy.Rules[i].Deadline == nil || s.Policy.Rules[i].Reviewers != nil {
			t.Fatal("a rename dropped the deadline together with the replaced reviewers", s.Policy.Rules)
		}
		if s.Policy.ruleIndex(ReviewersRuleID("o/r")) >= 0 || s.Policy.ruleIndex(ReviewersRuleID("o/mid")) >= 0 {
			t.Fatal("a former name still has a rule another repository would edit", s.Policy.Rules)
		}
	}
}

// Whoever is fixing a pull request keeps the claim, and what was published
// about a merged one still has its job when the journal is trimmed.
func TestRenameKeepsClaimsAndReports(t *testing.T) {
	j, p := nativeJournal(t)
	failing := p
	failing.PR, failing.Merge, failing.Reason = 2, "fix", "CI failed"
	clean := func(p Pull) Event {
		return Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: base}}}
	}
	j.record(clean(p), clean(failing), Event{Work: &WorkEvent{Target: failing.Target, Action: "claim", Host: "mac", Runner: "manual"}})
	receipt := j.s.Seq
	g := approvedReport(j.s, ReportGrant{Target: p.Target, Kind: "create", Actor: "owner", BodyDigest: reportHash("summary")})
	j.record(Event{Report: &g})
	j.record(Event{Reported: &ReportOutcome{Receipt: j.s.Seq, Digest: g.Digest, Status: "confirmed", SummaryID: 17}})
	merged := p
	merged.Closed, merged.Merged = true, true
	j.record(clean(merged), Event{Rename: &Rename{From: "o/r", To: "o/new"}})
	failing.Repo, failing.HeadRepo = "o/new", "o/new"
	j.record(clean(failing))
	for _, s := range j.both() {
		if w := s.Jobs[failing.Key()].Work; w == nil || w.Receipt != receipt || w.Acknowledged || w.Repo != "o/new" || w.PolicyRevision != s.PolicyFor("o/new") {
			t.Fatal("a rename took the work from whoever is doing it", w)
		}
		if s.ReportSummaryID("o/new#1") != 17 || s.ReportSummaryID("o/r#1") != 0 {
			t.Fatal("a rename lost the published summary")
		}
		n, err := s.Snapshot()
		if err != nil || n.Validate() != nil {
			t.Fatal("the journal cannot be trimmed after a rename", err)
		}
	}
}

func TestRenameKeepsWhatWasSpent(t *testing.T) {
	j, p := nativeJournal(t)
	cents, limit := int64(60), int64(100)
	j.edit("cubic", func(r *Reviewer) { r.EstimateCents = &cents })
	j.record(set(Rule{ID: ReviewersRuleID("o/r"), Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": gate}, Only: true, BudgetCents: &limit}))
	j.ask(p, "cubic")
	j.record(Event{Rename: &Rename{From: "o/r", To: "o/new"}})
	next := p
	next.Repo, next.HeadRepo, next.PR = "o/new", "o/new", 2
	j.record(Event{Pull: &next, Snapshot: true})
	for _, s := range j.both() {
		if s.Usage[ReviewersRuleID("o/new")] != 60 || s.NextCommand("cubic", s.Now) != nil {
			t.Fatal("a rename gave the budget back", s.Usage)
		}
	}
}

// Going on without a reviewer is about one pull request, whatever its
// repository is called. The old name can belong to another one by then.
func TestRenameKeepsWhoWasLeftOut(t *testing.T) {
	j, p := nativeJournal(t)
	left := Rule{ID: WithoutRuleID("o/r", p.PR), Scope: Scope{Repo: "o/r", PRs: []int{p.PR}}, Reviewers: map[string]Selection{"cubic": {Mode: "off"}}}
	j.record(set(left), Event{Rename: &Rename{From: "o/r", To: "o/new"}})
	check := func(names int) {
		t.Helper()
		for _, s := range j.both() {
			i := s.Policy.ruleIndex(WithoutRuleID("o/new", p.PR))
			if i < 0 || s.Policy.Rules[i].Scope.Repo != "o/new" || s.Policy.ruleIndex(left.ID) >= 0 || len(s.Policy.Rules[i].Reviewers) != names {
				t.Fatalf("%+v", s.Policy.Rules)
			}
		}
	}
	check(1)
	// It was read under both names, and somebody was left out under each.
	left.Reviewers = map[string]Selection{"rabbit": {Mode: "off"}}
	j.record(Event{Repo: &RepoRecord{Repo: "o/r"}}, set(left), Event{Rename: &Rename{From: "o/r", To: "o/new"}})
	check(2)
}

// One pull request was read under both names before the rename was noticed.
func TestRenameKeepsTheRecordInUse(t *testing.T) {
	for _, tc := range []struct{ old, now, want string }{
		{"", "", ""}, {"old", "", "old"}, {"", "new", "new"}, {"old", "new", "refused"},
	} {
		j, p := nativeJournal(t)
		p.Branch = "o/r" // a branch may be called anything
		now := p
		now.Repo, now.HeadRepo = "o/new", "o/new"
		j.record(Event{Repo: &RepoRecord{Repo: "o/new"}}, Event{Pull: &p, Snapshot: true}, Event{Pull: &now, Snapshot: true})
		if tc.old != "" {
			j.record(Event{Hold: &Hold{Target: p.Target, Reason: tc.old}})
		}
		if tc.now != "" {
			j.record(Event{Hold: &Hold{Target: now.Target, Reason: tc.now}})
		}
		rename := Event{Rename: &Rename{From: "o/r", To: "o/new"}}
		if tc.want == "refused" {
			j.refuses(rename, "both are in use")
			continue
		}
		j.record(rename)
		for _, s := range j.both() {
			job := s.Jobs[now.Key()]
			if job == nil || job.Hold != tc.want || job.Pull.Branch != "o/r" || s.Jobs[p.Key()] != nil {
				t.Fatalf("holds %q and %q: got %+v", tc.old, tc.now, job)
			}
		}
	}
}

func TestRenameKeepsACancelledRound(t *testing.T) {
	j, p := nativeJournal(t)
	now := p
	now.Repo, now.HeadRepo = "o/new", "o/new"
	j.record(Event{Repo: &RepoRecord{Repo: "o/new"}}, Event{Pull: &now, Snapshot: true}, cancelOf(p))
	sent := j.ask(now, "codex")
	j.record(Event{Pull: &now, Snapshot: true, Reviews: []Review{{Request: Request{now.Target, "codex"}, Result: "clean", Observed: sent.Add(500 * time.Millisecond)}}},
		Event{Rename: &Rename{From: "o/r", To: "o/new"}})
	for _, s := range j.both() {
		if s.Jobs[now.Key()].Rounds[now.Head].cancelled.IsZero() {
			t.Fatal("goes on with a round somebody cancelled")
		}
	}
}

// Reviews that are over do not make a record one that somebody relies on.
func TestRenameAfterReviewsUnderBothNames(t *testing.T) {
	j, p := nativeJournal(t)
	p.StackBase, p.BaseBranch = "o/r", "o/r" // an integration branch
	now := p
	now.Repo, now.HeadRepo = "o/new", "o/new"
	j.record(Event{Repo: &RepoRecord{Repo: "o/new"}})
	for _, pull := range []Pull{p, now} {
		j.record(Event{Pull: &pull, Snapshot: true})
		sent := j.ask(pull, "codex")
		j.record(Event{Pull: &pull, Snapshot: true, Reviews: []Review{{Request: Request{pull.Target, "codex"}, Result: "clean", Observed: sent.Add(500 * time.Millisecond)}}})
	}
	last := j.s.commands[j.s.latestCommand[Request{now.Target, "codex"}]].Outcome.CommentID
	j.record(Event{Rename: &Rename{From: "o/r", To: "o/new"}})
	for _, s := range j.both() {
		if job := s.Jobs[now.Key()]; len(s.Jobs) != 1 || job.Pull.StackBase != "o/r" || !s.AlreadyPosted(now.Key(), last) {
			t.Fatal("kept the wrong record", len(s.Jobs), job.Pull.StackBase)
		}
	}
}

func TestLocalModelWorksWhileAFixIsDue(t *testing.T) {
	j, p := nativeJournal(t)
	last := gate
	last.Stage = 1
	j.record(set(Rule{ID: "order", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": gate, "local": last}}))
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "findings", Observed: base, Findings: []Finding{{ID: "review:1", Title: "bug", Head: p.Head}}}}})
	if d := why(t, j.s, p.Target, j.s.Now, "fix"); reviewer(d, "local").Status != "ready" || j.s.Next("local", j.s.Now) == nil {
		t.Fatal("the model reviewer shows ready but cannot be given the work", d.Reviewers)
	}
	j.record(Event{Work: &WorkEvent{Target: p.Target, Action: "claim", Host: "mac", Runner: "manual"}})
	if j.s.Next("local", j.s.Now) == nil {
		t.Fatal("a person fixing the same pull request stopped the review")
	}
	behind := p
	behind.Behind, behind.Merge = true, "fix"
	j.record(Event{Pull: &behind, Snapshot: true})
	if j.s.Next("local", j.s.Now) != nil {
		t.Fatal("asked for a review of a branch that needs an update first")
	}
}

// A model review starts by hand, one pull request at a time.
func TestAModelReviewWaitsForSomebody(t *testing.T) {
	const start = "crq review local o/r 1"
	j, p := nativeJournal(t)
	j.record(set(Rule{ID: "model", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"local": gate}}))
	see := func(p Pull, codex string) {
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: codex, Observed: j.s.Now}}})
	}
	see(p, "running")
	if d := why(t, j.s, p.Target, j.s.Now, "review"); !strings.Contains(d.Reason, start) {
		t.Fatal("nobody hears what to run:", d.Reason)
	}
	see(p, "clean")
	d := why(t, j.s, p.Target, j.s.Now, "blocked")
	if !strings.Contains(d.Reason, start) || reviewer(d, "local").Start != start || d.DecisionPacket == nil || d.DecisionPacket.Kind != "review_to_start" {
		t.Fatalf("nothing else can happen, and nobody hears why: %s %+v", d.Reason, d.DecisionPacket)
	}
	if next := j.s.Next("local", j.s.Now); next == nil || next.Target != p.Target {
		t.Fatal("the command would be refused", next)
	}

	first := p
	first.PR, first.Head, first.Branch = 2, strings.Repeat("c", 40), "first"
	see(first, "clean")
	j.record(Event{Prioritize: &first.Target})
	why(t, j.s, first.Target, j.s.Now, "blocked")
	d = why(t, j.s, p.Target, j.s.Now, "blocked")
	if turn := j.s.Turn(d, j.s.Now); reviewer(d, "local").Start != "crq review local o/r 2" || turn.Code != "reviewer_to_start" || turn.WaitsFor != "o/r#2" ||
		turn.Reason != "Local is a model reviewer, it reviews o/r#2 first, and somebody has to run crq review local o/r 2 where crq serve runs." {
		t.Fatal("its own command is refused while another one is first:", d.Reason, turn)
	}

	// A second model reviewer is still busy with the first one. That does not
	// move by itself either.
	j.s.Policy.Reviewers["second"] = Reviewer{Model: "gpt"}
	j.record(set(Rule{ID: "second", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"second": gate}}))
	req := Request{first.Target, "local"}
	j.record(Event{Request: &req, RequestID: "first", ReviewBase: first.BaseHead})
	j.record(Event{Review: &Review{Request: req, Handoff: j.s.Seq, Result: "clean", Observed: j.s.Now}})
	if d := why(t, j.s, p.Target, j.s.Now, "blocked"); !strings.Contains(d.Reason, start) || reviewer(d, "second").After != "o/r#2" {
		t.Fatal("waits for a review that nobody starts:", d.Reason)
	}

	// A pull request from a fork gets no command, and is in nobody's way.
	first.HeadRepo, first.Head = "fork/r", strings.Repeat("d", 40)
	j.record(Event{Pull: &first, Snapshot: true}, Event{Prioritize: &first.Target})
	if next := j.s.NextCommand("codex", j.s.Now); next == nil || next.Target != first.Target {
		t.Fatal("codex is no longer asked about a fork", next)
	}
	see(first, "clean")
	if d := why(t, j.s, first.Target, j.s.Now, "blocked"); reviewer(d, "local").Start != "" || !strings.Contains(d.Reason, "from a fork") ||
		j.s.Turn(d, j.s.Now).Code != "reviewer_unavailable" {
		t.Fatal("offered a review that is refused for a fork:", d.Reason)
	}
	if d := why(t, j.s, p.Target, j.s.Now, "blocked"); !strings.Contains(d.Reason, start) {
		t.Fatal("a fork keeps the others waiting:", d.Reason)
	}
}

func TestEarlierInstallationsAreRemembered(t *testing.T) {
	j, p := nativeJournal(t)
	old := p
	old.PR = 7
	j.s.Prior = map[string]ImportedJob{"o/r#7": {Head: p.Head[:9], Finalized: true, ReviewedHeads: []string{p.Head[:9]},
		Commands: []ImportedCommand{{Reviewer: "codex", ID: 77, At: base.Add(-time.Hour)}}}}
	apply(t, j.s, Event{At: j.s.Now, Version: JournalVersion, Pull: &old, Snapshot: true})
	d, err := j.s.Why("o/r", 7, j.s.Now)
	if err != nil || d.ReviewedHeads != 1 || reviewer(d, "codex").Status != "observing" || j.s.NextCommand("codex", j.s.Now).PR == 7 {
		t.Fatalf("a commit finished before the migration is asked about again: %+v %v", d.Reviewers, err)
	}
	next := old
	next.Head = strings.Repeat("c", 40)
	apply(t, j.s, Event{At: j.s.Now, Version: JournalVersion, Pull: &next, Snapshot: true})
	if d, _ := j.s.Why("o/r", 7, j.s.Now); reviewer(d, "codex").Status != "ready" {
		t.Fatal("a new commit is not reviewed", d.Reviewers)
	}
}

func TestReviewerIdentityIsFixed(t *testing.T) {
	j, _ := nativeJournal(t)
	price := int64(25)
	cubic := j.s.Policy.Reviewers["cubic"]
	cubic.EstimateCents = &price
	j.record(Event{ReviewerEdit: &ReviewerEdit{Name: "cubic", Set: cubic}},
		Event{ReviewerEdit: &ReviewerEdit{Name: "extra", Set: Reviewer{Login: "extra[bot]"}}},
		Event{Filters: &Filters{SkipAuthors: []string{"dependabot[bot]"}, SkipMarker: "<!-- skip -->"}})
	for _, s := range j.both() {
		if *s.Policy.Reviewers["cubic"].EstimateCents != 25 || s.Policy.Reviewers["extra"].Login == "" || len(s.Filters().SkipAuthors) != 1 {
			t.Fatal("settings did not survive replay")
		}
	}
	cubic.Login = "someone[bot]"
	j.refuses(Event{ReviewerEdit: &ReviewerEdit{Name: "cubic", Set: cubic}}, "stable identity")
	j.refuses(Event{Filters: &Filters{SkipAuthors: []string{"Dependabot"}}}, "lowercase")
}

// testdata/native-21.jsonl was recorded by the last program that wrote version
// 21, with what it made of it. There every option it left out means off.
func TestVersion21KeepsItsSettings(t *testing.T) {
	data, err := os.ReadFile("testdata/native-21.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/native-21.txt")
	if err != nil {
		t.Fatal(err)
	}
	s, err := Replay(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	// That program also started journals with a snapshot of its own version.
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	snap.Version = 23 // the last one that did
	restored, err := snap.Restore()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*State{s, restored, trimmed(t, s)} {
		var got strings.Builder
		for _, r := range s.Repos() {
			fmt.Fprintf(&got, "%s autofix=%t merge=%q keep_requests=%t commands=%t auto_report=%t auto_cleanup=%t\n", r.Repo, r.Autofix, r.Merge, r.KeepRequests, r.Commands, r.AutoReport, r.AutoCleanup)
		}
		for _, d := range s.Decisions(s.Now) {
			fmt.Fprintf(&got, "%s %s: %s [%s] %s\n", d.Pull.Key(), d.Action, d.Reason, d.AutofixBlocked, modes(d))
		}
		if got.String() != string(want) {
			t.Fatalf("got\n%s\nwant\n%s", got.String(), want)
		}
	}
	// A value for everywhere changes none of them until somebody lets it.
	before := s.Repos()
	e := Event{At: s.Now, Version: JournalVersion, Repo: &RepoRecord{Repo: Everywhere, Options: Options{Merge: new("rebase"), KeepRequests: new(true)}}}
	apply(t, s, e)
	if !slices.Equal(before, s.Repos()) {
		t.Fatal("an old record followed a new value", s.Repos())
	}
}

func TestOptionsComeFromTheNearestRecord(t *testing.T) {
	j, p := nativeJournal(t)
	at := func(repo string) Switches {
		r, _ := j.s.RepoSettings(repo)
		return r.Switches
	}
	put := func(repo string, o Options) { j.record(Event{Repo: &RepoRecord{Repo: repo, Options: o}}) }
	put(Everywhere, Options{Merge: new("squash"), Autofix: new(true), AutoReport: new(true)})
	put("o/*", Options{Autofix: new(false)})
	put("p/one", Options{})
	put("o/r", Options{Merge: new("")})
	for _, s := range j.both() {
		if s.MergeMethod("o/r") != "" || s.MergeMethod("o/two") != "squash" || s.MergeMethod("p/one") != "squash" ||
			s.mayAutofix("o/r") || !s.mayAutofix("p/one") || !s.AutoReports("o/r") {
			t.Fatal("not the nearest value", s.Repos())
		}
		if len(s.Owners()) != 1 || len(s.Repos()) != 3 || s.Owns(Everywhere) && slices.ContainsFunc(s.Repos(), func(r RepoSettings) bool { return r.Repo == Everywhere }) {
			t.Fatal("everywhere is no repository", s.Repos())
		}
	}
	// Taking the owner's word back leaves what holds everywhere.
	j.record(Event{Repo: &RepoRecord{Repo: "o/*", Removed: true, Reason: "enough"}})
	if !at("o/two").Autofix || at("o/r").Merge != "" {
		t.Fatal(at("o/two"), at("o/r"))
	}
	// Folding comments away needs the report they go into, wherever that is set.
	put("o/two", Options{AutoCleanup: new(true)})
	j.refuses(Event{Repo: &RepoRecord{Repo: "o/two", Options: Options{AutoCleanup: new(true), AutoReport: new(false)}}}, "needs auto_report")
	put(Everywhere, Options{})
	if j.s.AutoCleanup("o/two") {
		t.Fatal("cleans up without a report")
	}
	j.refuses(Event{Repo: &RepoRecord{Repo: Everywhere, Removed: true, Reason: "no"}}, "nothing else")

	// A merge that is on its way holds up what would change it, and only that.
	put("o/r", Options{Merge: new("squash")})
	j.record(Event{Pull: &p, Snapshot: true, Reviews: reviewed(p)})
	m := mergeOf(p)
	j.record(Event{Merge: &m})
	put(Everywhere, Options{Merge: new("rebase")})
	j.refuses(Event{Repo: &RepoRecord{Repo: Everywhere, Options: Options{Commands: new(true)}}}, "being merged")
	if e := (Event{At: j.s.Now, Version: 23, Repo: &RepoRecord{Repo: Everywhere}}); j.s.Check(e) == nil {
		t.Fatal("an older record speaks for everywhere")
	}
	snap, err := j.s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snap.Version = 23; snap.Validate() == nil {
		t.Fatal("an older snapshot speaks for everywhere")
	}
	// Zero is what such a record left out, so writing it changes nothing.
	gone := RepoRecord{Repo: "p/one", Removed: true, Reason: "done", Options: Options{Autofix: new(false), Merge: new("")}}
	if err := j.s.Check(Event{At: j.s.Now, Version: 23, Repo: &gone}); err != nil {
		t.Fatal(err)
	}
	gone.Autofix = new(true)
	if j.s.Check(Event{At: j.s.Now, Version: 23, Repo: &gone}) == nil {
		t.Fatal("an older removal has options")
	}
}

func TestSettingsSavedTogether(t *testing.T) {
	j, p := nativeJournal(t)
	before, revision := j.s.Seq, j.s.SettingsRevision()
	need := Rule{ID: ReviewersRuleID("o/new"), Scope: Scope{Repo: "o/new"}, Reviewers: map[string]Selection{"shy": gate}, Only: true}
	batch := []Event{
		{ReviewerEdit: &ReviewerEdit{Name: "shy", Set: Reviewer{Login: "shy[bot]"}}}, // the rule needs it
		{RuleEdit: &RuleEdit{ID: need.ID, Set: &need}},
		{Repo: &RepoRecord{Repo: "o/new"}},
		{Filters: &Filters{SkipLabels: []string{"wip"}}},
		{Outage: &Outage{Reviewer: "cubic", Owner: "o", Since: base, Manual: true, Means: "no credits"}},
	}
	bad := need
	bad.Reviewers = map[string]Selection{"nobody": gate}
	j.refuses(Event{Batch: append(slices.Clone(batch), Event{RuleEdit: &RuleEdit{ID: bad.ID, Set: &bad}})}, "unknown reviewer")
	j.refuses(Event{Batch: []Event{batch[0], {Hold: &Hold{Target: p.Target, Reason: "x"}}}}, "only settings")
	j.refuses(Event{Batch: batch[:1]}, "two changes")
	if j.s.Seq != before || j.s.Policy.Reviewers["shy"].Login != "" {
		t.Fatal("a refused change left something behind")
	}
	// What the copy came to is what the real one comes to, also where two
	// changes of one batch meet on a request that is out.
	j.ask(p, "codex")
	short, long := j.s.Policy.Reviewers["codex"], j.s.Policy.Reviewers["codex"]
	short.Lease, short.Slots, long.Lease, long.Slots = Duration(5*time.Minute), 1, Duration(2*time.Hour), 1
	batch = append(batch, Event{ReviewerEdit: &ReviewerEdit{Name: "codex", Set: short}}, Event{ReviewerEdit: &ReviewerEdit{Name: "codex", Set: long}})
	tried, err := j.s.Try(Event{At: j.s.Now, Batch: batch})
	if err != nil {
		t.Fatal(err)
	}
	real, err := j.s.Clone()
	if err != nil {
		t.Fatal(err)
	}
	real.Accept(Event{At: j.s.Now, Version: JournalVersion, Batch: batch})
	if diff := stateDiff(tried, real); diff != "" {
		t.Fatal(diff)
	}
	before = j.s.Seq
	j.record(Event{Batch: batch})
	for _, s := range j.both() {
		if s.Seq != before+1 || s.SettingsRevision() != s.Seq || s.SettingsRevision() == revision || !s.Owns("o/new") ||
			s.Policy.ruleIndex(need.ID) < 0 || len(s.Filters().SkipLabels) != 1 || !s.AccountOut("cubic", "o/r") || s.PolicyFor("o/new") != s.Seq {
			t.Fatalf("saved only part of it: %+v", s.repos)
		}
	}
	// What crq learns by itself is not a person's change.
	revision = j.s.SettingsRevision()
	j.record(Event{Repo: &RepoRecord{Repo: "o/new", ID: 9}}, Event{Pull: &p, Snapshot: true})
	if j.s.SettingsRevision() != revision {
		t.Fatal("somebody's unsaved change would be refused for nothing")
	}
}

// What is saved together happens at once. Rules that only hold between two of
// the changes start no round, so nobody is late in one later.
func TestABatchStartsNoRoundHalfway(t *testing.T) {
	j, p := nativeJournal(t)
	optional := map[string]Selection{"codex": {Mode: "optional"}}
	j.record(set(Rule{ID: "app", Scope: Scope{Repo: "o/r"}, Reviewers: optional, Only: true}))
	head := p
	head.Head = strings.Repeat("d", 40)
	j.record(Event{Pull: &head, Snapshot: true})
	pinned := Rule{ID: "one", Scope: Scope{Repo: "o/r", PRs: []int{p.PR}}, Reviewers: optional, Only: true}
	j.record(Event{Batch: []Event{{RuleEdit: &RuleEdit{ID: "app"}}, set(pinned)}})
	for _, s := range j.both() {
		if started := s.Jobs[p.Key()].Rounds[head.Head].Started; !started.IsZero() {
			t.Fatal("a round began at", started)
		}
	}
	j.at = 3 * time.Hour
	j.record(Event{RuleEdit: &RuleEdit{ID: "one"}})
	for _, s := range j.both() {
		if d := why(t, s, head.Target, s.Now, "review"); reviewer(d, "codex").Status != "ready" {
			t.Fatalf("%+v", d.Reviewers)
		}
	}
}

func TestABatchBringsAccountsBackLast(t *testing.T) {
	j, p := nativeJournal(t)
	j.ask(p, "codex")
	off := Rule{ID: "pause", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": {Mode: "off"}, "cubic": gate}}
	j.record(Event{Outage: &Outage{Reviewer: "codex", Owner: "o", Since: j.s.Now, Manual: true, Means: "no credits"}}, set(off))
	j.at = time.Hour
	j.record(Event{Tick: true})
	j.record(Event{Batch: []Event{{Outage: &Outage{Reviewer: "codex", Owner: "o", Back: j.s.Now}}, {RuleEdit: &RuleEdit{ID: off.ID}}}})
	for _, s := range j.both() {
		if d := why(t, s, p.Target, s.Now, "review"); reviewer(d, "codex").Status != "ready" {
			t.Fatalf("%+v", d.Reviewers)
		}
	}
}
