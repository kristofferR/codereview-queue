package v3

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// said is what the list says about key, or about settings if key is empty,
// after the first n entries.
func (j *journal) said(key string, n int) []string {
	j.t.Helper()
	var out []string
	for i, s := range j.both() {
		var lines []string
		for _, a := range s.activity[n:] {
			if text, _ := a.Says(); a.Key == key {
				lines = append(lines, text)
			}
		}
		if i > 0 && !slices.Equal(lines, out) {
			j.t.Fatalf("a restart remembers something else:\n%s\n%s", strings.Join(lines, "\n"), strings.Join(out, "\n"))
		}
		out = lines
	}
	return out
}

func (j *journal) tells(key string, n int, want ...string) {
	j.t.Helper()
	if got := j.said(key, n); !slices.Equal(got, want) {
		j.t.Fatalf("got:\n%s\n\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestWhatHappenedToAPullRequest(t *testing.T) {
	j, p := nativeJournal(t)
	never := Duration(0)
	j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate}, Deadline: &never}))
	n := len(j.s.activity)
	p.PR, p.Author, p.Opened = 7, "alex", j.s.Now.Add(-time.Minute)
	key := p.Key()
	see := func(reviews ...Review) { j.record(Event{Pull: &p, Snapshot: true, Reviews: reviews}) }
	said := func(name, result string, found ...Finding) Review {
		return Review{Request: Request{p.Target, name}, Result: result, Observed: j.s.Now, Findings: found}
	}
	see()
	see() // nothing new
	j.record(Event{Prioritize: &p.Target})
	j.ask(p, "codex")
	j.ask(p, "rabbit")
	limited := said("rabbit", "retry")
	limited.RetryAt = new(j.s.Now.Add(time.Hour))
	wrong := said("codex", "findings", Finding{ID: "a", Title: "Off by one", Head: p.Head}, Finding{ID: "b", Title: "Leaks", Head: p.Head})
	see(wrong, limited)
	see(wrong, limited)
	claim := WorkEvent{Target: p.Target, Action: "claim", Host: "agent-1", Machine: "desk", Agent: "Claude", Runner: "manual", Lease: Duration(ManualLease), FixBase: p.Head}
	j.record(Event{Work: &claim})
	work := claim
	work.Receipt, work.Machine, work.Agent, work.Runner, work.Lease, work.FixBase = j.s.Seq, "", "", "", 0, ""
	j.record(Event{Resolve: &Resolution{Target: p.Target, ID: "b", Reason: "intended"}})
	old := p.Target
	p.Head = strings.Repeat("e", 40)
	see()
	work.Target, work.Action, work.Commit = old, "finished", p.Head
	j.record(Event{Work: &work})
	see(said("codex", "clean"))
	j.record(Event{Hold: &Hold{Target: p.Target, Reason: "wait for the design"}}, Event{Hold: &Hold{Target: p.Target, Release: true}})
	p.Closed, p.Merged, p.Merge = true, true, ""
	see(said("codex", "clean"))
	j.tells(key, n,
		"Opened by alex", "Moved to the front", "Asked Codex", "Asked Rabbit", "Rabbit has no allowance left for now", "Codex filed 2 findings",
		"Claude on desk started a fix", "Dismissed a finding: Leaks", "New commit eeeeeee", "Claude on desk pushed a fix", "Codex found nothing",
		"Paused: wait for the design", "Resumed", "Merged")
	for _, a := range j.s.activity {
		if a.Kind == "answered" && a.N > 0 {
			if _, level := a.Says(); level != "warn" {
				t.Fatal(level)
			}
		}
	}
}

func TestWhatDidNotGoAsItShould(t *testing.T) {
	j, p := nativeJournal(t)
	n := len(j.s.activity)
	refuse := func(retry time.Duration) {
		j.record(Event{Reserve: &Request{p.Target, "codex"}})
		d := &Delivery{Status: "blocked", Handoff: j.s.Seq, Reason: "/home/me is on fire", RetryAt: new(j.s.Now.Add(retry))}
		j.record(Event{Delivery: d})
	}
	refuse(3 * time.Second) // that is routine
	j.at += time.Minute
	refuse(10 * time.Minute)
	j.at += 11 * time.Minute
	refuse(10 * time.Minute) // still the same
	j.at += 11 * time.Minute
	j.record(Event{Reserve: &Request{p.Target, "codex"}})
	sent := j.s.Seq
	j.record(Event{Delivery: &Delivery{Status: "uncertain", Handoff: sent, Reason: "lost"}},
		Event{Delivery: &Delivery{Status: "adopted", Handoff: sent, CommentID: 9, CreatedAt: j.s.Now, Actor: "me"}})
	j.record(Event{Outage: &Outage{Reviewer: "codex", Owner: "o", Since: j.s.Now, Means: "no credits", Evidence: p.Key()}},
		Event{Outage: &Outage{Reviewer: "codex", Owner: "o", Back: j.s.Now}})
	j.tells(p.Key(), n, "Codex could not be asked", "Asked Codex, but GitHub has not confirmed it", "Asked Codex", "Codex cannot review for o, its account is out")
	j.tells("", n, "Codex can review for o again")
	for _, a := range j.s.activity {
		if text, _ := a.Says(); strings.Contains(text, "/home") {
			t.Fatal("shows this machine's own error", text)
		}
	}
}

func TestWhatSomebodyChanged(t *testing.T) {
	j, p := nativeJournal(t)
	n := len(j.s.activity)
	only := map[string]Selection{"codex": gate, "cubic": gate}
	left := Rule{ID: WithoutRuleID("o/r", p.PR), Scope: Scope{Repo: "o/r", PRs: []int{p.PR}}, Reviewers: map[string]Selection{"cubic": {Mode: "off"}}}
	j.record(Event{Repo: &RepoRecord{Repo: "o/new"}}, Event{Repo: &RepoRecord{Repo: "o/new", ID: 9}},
		Event{Repo: &RepoRecord{Repo: "o/new", ID: 9, Options: Options{Commands: new(true)}}},
		Event{Repo: &RepoRecord{Repo: Everywhere, Options: Options{Commands: new(true)}}},
		Event{Repo: &RepoRecord{Repo: "o/two", Removed: true, Reason: "archived"}},
		Event{Rename: &Rename{From: "o/new", To: "o/newer"}},
		Event{Batch: []Event{set(Rule{ID: ReviewersRuleID("o/r"), Scope: Scope{Repo: "o/r"}, Reviewers: only}), set(Rule{ID: "docs", Scope: Scope{Label: "docs"}, OnePass: new(true)})}},
		Event{RuleEdit: &RuleEdit{ID: "docs"}}, Event{Filters: &Filters{SkipLabels: []string{"wip"}}}, set(left), Event{RuleEdit: &RuleEdit{ID: left.ID}})
	j.edit("codex", func(r *Reviewer) { r.Slots = 2 })
	j.record(Event{ReviewerEdit: &ReviewerEdit{Name: "learned", Set: Reviewer{Login: "learned[bot]"}}})
	j.tells("", n, "Added o/newer", "Changed the options for o/newer", "Changed the options for every repository", "Removed o/two", "o/new is called o/newer now",
		"Changed who reviews o/r", "Changed the rule docs", "Removed the rule docs", "Changed which pull requests are left out", "Changed how Codex is asked")
	j.tells(p.Key(), n, "Goes on without Cubic", "Waits for Cubic again")
}

// Whatever was there long before crq looked is no news.
func TestAnOldPullRequestIsNoNews(t *testing.T) {
	j, p := nativeJournal(t)
	n := len(j.s.activity)
	p.PR, p.Opened = 8, j.s.Now.Add(-48*time.Hour)
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: base.Add(-time.Hour)}}})
	j.tells(p.Key(), n, "crq began to follow it")
	p.PR, p.Closed = 9, true
	j.record(Event{Pull: &p, Snapshot: true})
	j.tells(p.Key(), n)
}

func TestActivityStaysShort(t *testing.T) {
	s := New()
	for range 2 * keepActivity {
		s.Seq++
		s.happened("prioritized", Activity{Key: "o/r#1"})
	}
	if n := len(s.activity); n < keepActivity || n >= 2*keepActivity || s.activity[n-1].Seq != s.Seq {
		t.Fatal(n)
	}
	s.activity = nil
	for i := range 2 * keepActivity { // all of one record
		s.happened("settings", Activity{Repo: fmt.Sprint("o/r", i)})
	}
	if len(s.activity) != 2*keepActivity {
		t.Fatal("cut a record in half", len(s.activity))
	}
}

// One thing is told once, however GitHub shows it.
func TestNothingIsToldTwice(t *testing.T) {
	t.Run("an answer that was missing for a moment", func(t *testing.T) {
		j, p := nativeJournal(t)
		n := len(j.s.activity)
		clean := []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: j.s.Now}}
		j.record(Event{Pull: &p, Snapshot: true, Reviews: clean}, Event{Pull: &p, Snapshot: true}, Event{Pull: &p, Snapshot: true, Reviews: clean})
		j.tells(p.Key(), n, "Codex found nothing")
	})
	t.Run("an answer that changed", func(t *testing.T) {
		j, p := nativeJournal(t)
		n := len(j.s.activity)
		found := Review{Request: Request{p.Target, "codex"}, Result: "findings", Observed: j.s.Now, Findings: []Finding{{ID: "a", Title: "Wrong", Head: p.Head}}}
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{found}})
		clean := Review{Request: found.Request, Result: "clean", Observed: j.s.Now.Add(time.Second)}
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{clean}})
		j.record(Event{Tick: true})
		found.Observed, found.Findings = j.s.Now, []Finding{{ID: "b", Title: "Something else", Head: p.Head}}
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{found}})
		j.tells(p.Key(), n, "Codex filed 1 finding", "Codex found nothing", "Codex filed 1 finding")
	})
	t.Run("a finding after it had found nothing", func(t *testing.T) {
		j, p := nativeJournal(t)
		n := len(j.s.activity)
		clean := Review{Request: Request{p.Target, "codex"}, Result: "clean", Observed: j.s.Now}
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{clean}}, Event{Tick: true})
		found := Review{Request: clean.Request, Result: "findings", Observed: j.s.Now, Findings: []Finding{{ID: "a", Title: "Wrong", Head: p.Head}}}
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{clean, found}}, Event{Pull: &p, Snapshot: true, Reviews: []Review{clean, found}})
		j.tells(p.Key(), n, "Codex found nothing", "Codex filed 1 finding")
	})
	t.Run("a pull request that closes while crq merges it", func(t *testing.T) {
		for _, merged := range []bool{false, true} { // at another commit
			j, p := nativeJournal(t)
			j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Merge: new("squash")}}}, Event{Pull: &p, Snapshot: true, Reviews: reviewed(p)})
			n, m := len(j.s.activity), mergeOf(p)
			j.record(Event{Merge: &m})
			m.Receipt = j.s.Seq
			want := []string{"Closed without a merge", "GitHub did not merge it"}
			if p.Closed, p.Merge = true, ""; merged {
				p.Merged, p.Head, want = true, strings.Repeat("e", 40), []string{"New commit eeeeeee", "Merged", "GitHub did not merge it"}
			}
			j.record(Event{Pull: &p, Snapshot: true})
			m.Status, m.Reason, m.RetryAt = MergeBlocked, "it closed", j.s.Now.Add(time.Hour)
			j.record(Event{Merge: &m})
			j.tells(p.Key(), n, want...)
		}
	})
	t.Run("a merge that GitHub shows before it says so", func(t *testing.T) {
		for request, want := range map[string]string{"630b9d5e-3f2a-4f7e": "Merged by crq", "": "Merged"} {
			j, p := nativeJournal(t)
			j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Merge: new("squash")}}}, Event{Pull: &p, Snapshot: true, Reviews: reviewed(p)})
			n, m := len(j.s.activity), mergeOf(p)
			j.record(Event{Merge: &m})
			m.Receipt = j.s.Seq
			if m.Request = request; request != "" {
				m.Status = MergeAccepted
				j.record(Event{Merge: &m})
			}
			p.Closed, p.Merged, p.Merge = true, true, ""
			j.record(Event{Pull: &p, Snapshot: true, Reviews: reviewed(p)})
			m.Status = MergeMerged
			j.record(Event{Merge: &m})
			j.tells(p.Key(), n, want)
		}
	})
	t.Run("a commit that goes and comes back", func(t *testing.T) {
		j, p := nativeJournal(t)
		n, old := len(j.s.activity), p.Head
		for _, head := range []string{strings.Repeat("e", 40), old} {
			p.Head = head
			j.record(Event{Pull: &p, Snapshot: true})
		}
		j.tells(p.Key(), n, "New commit eeeeeee", "New commit "+old[:7])
	})
}

func TestAPushStartsObstaclesOver(t *testing.T) {
	j, p := nativeJournal(t)
	n := len(j.s.activity)
	for _, head := range []string{p.Head, strings.Repeat("e", 40)} {
		if p.Head != head {
			p.Head = head
			j.record(Event{Pull: &p, Snapshot: true})
		}
		j.record(Event{Reserve: &Request{p.Target, "codex"}})
		j.record(Event{Delivery: &Delivery{Status: "blocked", Handoff: j.s.Seq, Reason: "no", RetryAt: new(j.s.Now.Add(10 * time.Minute))}})
	}
	j.tells(p.Key(), n, "Codex could not be asked", "New commit eeeeeee", "Codex could not be asked")
}
