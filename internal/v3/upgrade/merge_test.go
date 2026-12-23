package upgrade

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
)

func sha(n int) string { return fmt.Sprintf("%040x", n) }

func ref[T any](v T) *T { return &v }

func required(names ...string) map[string]v3.Selection {
	out := map[string]v3.Selection{}
	for _, name := range names {
		out[name] = v3.Selection{Mode: "required", MustAnswer: true}
	}
	return out
}

// transferred is a writer for repo, driven through real events.
type transferred struct {
	t     *testing.T
	repo  string
	state *v3.State
	now   time.Time
	log   []v3.Event
}

func newJournal(t *testing.T, repo string, jobs map[string]v3.ImportedJob, rules ...v3.Rule) *transferred {
	j := &transferred{t: t, repo: repo, state: v3.New(), now: at(0)}
	for i := range rules {
		rules[i].Scope.Repo = repo
	}
	j.apply(v3.Event{Import: &v3.Import{
		SHA256: strings.Repeat("ab", 32), FenceID: "v3-" + strings.ReplaceAll(repo, "/", "-"), WriterHost: "box", Repos: []string{repo},
		SharedPrimary: true, InflightTimeout: v3.Duration(15 * time.Minute), Primary: "coderabbit",
		Policy: v3.Policy{Reviewers: catalog.Reviewers(), Rules: rules}, Jobs: jobs,
	}})
	return j
}

func (j *transferred) apply(e v3.Event) uint64 {
	j.t.Helper()
	j.now = j.now.Add(time.Second)
	e.At, e.Version = j.now, v3.JournalVersion
	seq, err := j.state.Apply(e)
	if err != nil {
		j.t.Fatalf("%s: %v", j.repo, err)
	}
	j.log = append(j.log, e)
	return seq
}

func (j *transferred) see(pr, head int, reviews ...v3.Review) v3.Target {
	j.t.Helper()
	target := v3.Target{Repo: j.repo, PR: pr, Head: sha(head)}
	for i := range reviews {
		reviews[i].Target = target
		reviews[i].Observed = j.now
	}
	j.apply(v3.Event{Snapshot: true, Reviews: reviews, Pull: &v3.Pull{Target: target, Title: "t", Branch: "b" + fmt.Sprint(pr), HeadRepo: j.repo,
		BaseBranch: "main", DefaultBranch: "main", BaseHead: sha(999), Merge: "ready", ManagedHead: true}})
	return target
}

func (j *transferred) ask(target v3.Target, reviewer string, comment int64) uint64 {
	j.t.Helper()
	seq := j.apply(v3.Event{Reserve: &v3.Request{Target: target, Reviewer: reviewer}})
	j.apply(v3.Event{Delivery: &v3.Delivery{Handoff: seq, Status: "posted", CommentID: comment, Actor: "op", CreatedAt: j.now}})
	return seq
}

func (j *transferred) source() Source { return Source{j.repo, j.state} }

// settings are what 2.x has recorded for these journals.
func settings(journals ...*transferred) *Settings {
	set := &Settings{Reviewers: catalog.Reviewers(), Transferred: map[string]string{},
		Default: v3.Rule{ID: "default", Reviewers: required("coderabbit", "codex"), Deadline: ref(v3.Duration(0)), MaxReviewRounds: ref(10)}}
	rabbit := set.Reviewers["coderabbit"]
	rabbit.Lease = v3.Duration(15 * time.Minute)
	set.Reviewers["coderabbit"] = rabbit
	for _, j := range journals {
		set.Transferred[j.repo] = j.state.Imported.FenceID
		set.Repos = append(set.Repos, v3.RepoSettings{Repo: j.repo, Switches: v3.Switches{Autofix: true}})
	}
	return set
}

func none() *History {
	return &History{Jobs: map[string]v3.ImportedJob{}, Holds: map[string]string{}, Answered: map[string]time.Time{}, Noticed: map[string]time.Time{}, InService: map[string]time.Time{}, Primary: "coderabbit"}
}

func join(t *testing.T, hist *History, journals ...*transferred) (*v3.Snapshot, *v3.State) {
	t.Helper()
	sources := []Source{}
	for _, j := range journals {
		sources = append(sources, j.source())
	}
	snap, err := Merge(sources, settings(journals...), hist, at(30))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var stored v3.Snapshot
	if err := v3.Decode(data, &stored); err != nil {
		t.Fatal(err)
	}
	after, err := stored.Restore()
	if err != nil {
		t.Fatal(err)
	}
	if changes := Compare(sources, after, at(30)); len(changes) > 0 {
		t.Fatalf("decisions changed: %+v", changes)
	}
	return snap, after
}

// Both journals counted from one. Their requests, claims and slots have to
// stay apart, and an agent keeps the receipt it saved.
func TestMergeKeepsRequestsAndClaimsApart(t *testing.T) {
	rules := func() v3.Rule { return v3.Rule{ID: "v2-1-1", Reviewers: required("coderabbit", "codex")} }
	a, b := newJournal(t, "o/a", nil, rules()), newJournal(t, "o/b", nil, rules())
	one := a.see(1, 1)
	asked := a.ask(one, "codex", 100)
	two := b.see(1, 2)
	if b.ask(two, "codex", 200) != asked {
		t.Fatal("the journals no longer use the same numbers")
	}
	refused := a.see(3, 5)
	number := a.apply(v3.Event{Reserve: &v3.Request{Target: refused, Reviewer: "codex"}})
	a.apply(v3.Event{Delivery: &v3.Delivery{Handoff: number, Status: "blocked", Reason: "reviewer already replied on this head"}})
	three := b.see(2, 3, v3.Review{Request: v3.Request{Reviewer: "codex"}, Result: "findings", Findings: []v3.Finding{{ID: "f1", Title: "wrong", Head: sha(3)}}},
		v3.Review{Request: v3.Request{Reviewer: "coderabbit"}, Result: "clean"})
	receipt := b.apply(v3.Event{Work: &v3.WorkEvent{Target: three, Action: "claim", Host: "agent-1", Runner: "manual", Lease: v3.Duration(v3.ManualLease), FixBase: sha(3)}})

	// GitHub has this one, and its answer was lost. The marker in the comment
	// is all that finds it again.
	lost := b.apply(v3.Event{Reserve: &v3.Request{Target: b.see(4, 6), Reviewer: "codex"}})

	snap, after := join(t, none(), a, b) // which compares the text of every request
	handoffs := map[uint64]v3.Request{}
	for _, c := range snap.Commands {
		handoffs[c.Handoff] = c.Request
	}
	if c := after.Commands()[len(snap.Commands)-1]; c.Repo != "o/b" || c.Handoff == lost || c.Marked != lost {
		t.Errorf("the lost request is %d, posted as %d and now looked for as %d", c.Handoff, lost, c.Marked)
	}
	if len(handoffs) != 4 || len(snap.Pending) != 3 {
		t.Fatalf("lost a request: %+v, pending %+v", handoffs, snap.Pending)
	}
	for _, p := range snap.Pending {
		if handoffs[p.Handoff] != p.Request {
			t.Fatalf("request %d now belongs to somebody else", p.Handoff)
		}
	}
	if w := after.Jobs["o/b#2"].Work; w == nil || w.Receipt != receipt {
		t.Fatalf("the agent's receipt %d changed: %+v", receipt, w)
	}
	// The claim goes on in the new journal, and new numbers follow all old ones.
	e := v3.Event{At: at(31), Version: v3.JournalVersion, Work: &v3.WorkEvent{Target: three, Action: "heartbeat", Host: "agent-1", Receipt: receipt}}
	if seq, err := after.Apply(e); err != nil || seq <= max(a.state.Seq, b.state.Seq) {
		t.Fatalf("heartbeat %d: %v", seq, err)
	}
	if !after.Native() || !after.Owns("o/a") || after.Imported != nil {
		t.Fatal("the merged journal still follows 2.x")
	}
}

// An agent in the middle of a fix does not notice the move. The number it was
// given still answers for its claim, in whichever journal that was.
func TestMergeLetsAnAgentFinish(t *testing.T) {
	journals := []*transferred{}
	numbers := []uint64{}
	for i, repo := range []string{"o/a", "o/b"} {
		j := newJournal(t, repo, nil, v3.Rule{ID: "base", Reviewers: required("codex")})
		target := j.see(1, i+1, v3.Review{Request: v3.Request{Reviewer: "codex"}, Result: "findings", Findings: []v3.Finding{{ID: "f", Title: "x", Head: sha(i + 1)}}})
		numbers = append(numbers, j.apply(v3.Event{Work: &v3.WorkEvent{Target: target, Action: "claim", Host: "agent-" + repo[2:], Runner: "manual",
			Lease: v3.Duration(v3.ManualLease), FixBase: target.Head}}))
		journals = append(journals, j)
	}
	if numbers[0] != numbers[1] {
		t.Fatal("the claims no longer have the same number")
	}
	_, after := join(t, none(), journals...)
	last, now := after.Seq, at(31)
	step := func(e v3.Event) uint64 {
		t.Helper()
		now = now.Add(time.Second)
		e.At, e.Version = now, v3.JournalVersion
		seq, err := after.Apply(e)
		if err != nil {
			t.Fatal(err)
		}
		return seq
	}
	for i, j := range journals {
		target, host := v3.Target{Repo: j.repo, PR: 1, Head: sha(i + 1)}, "agent-"+j.repo[2:]
		if _, err := after.Apply(v3.Event{At: now, Version: v3.JournalVersion, Work: &v3.WorkEvent{Target: target, Action: "heartbeat", Host: host, Receipt: numbers[i] + last}}); err == nil {
			t.Errorf("%s: another number answers for the claim", j.repo)
		}
		step(v3.Event{Work: &v3.WorkEvent{Target: target, Action: "checkpoint", Host: host, Receipt: numbers[i], Commit: sha(i + 11)}})
		pull := after.Jobs[target.Key()].Pull
		pull.Head = sha(i + 11) // pushed
		step(v3.Event{Snapshot: true, Pull: &pull})
		step(v3.Event{Work: &v3.WorkEvent{Target: target, Action: "finished", Host: host, Receipt: numbers[i], Commit: sha(i + 11)}})
		step(v3.Event{Work: &v3.WorkEvent{Target: target, Action: "ack", Host: host, Receipt: numbers[i]}})
		if w := after.Jobs[target.Key()].Work; w.Receipt != numbers[i] || !w.Pushed || !w.Acknowledged {
			t.Errorf("%s: %+v", j.repo, w)
		}
		// The next claim cannot get a number that somebody already has.
		step(v3.Event{Snapshot: true, Pull: &pull, Reviews: []v3.Review{{Request: v3.Request{Target: pull.Target, Reviewer: "codex"}, Result: "findings",
			Observed: now, Findings: []v3.Finding{{ID: "g", Title: "y", Head: pull.Head}}}}})
		if next := step(v3.Event{Work: &v3.WorkEvent{Target: pull.Target, Action: "claim", Host: host, Runner: "manual", Lease: v3.Duration(v3.ManualLease), FixBase: pull.Head}}); next <= last {
			t.Errorf("%s: the next claim is %d again", j.repo, next)
		}
	}
}

func TestMergeCarriesHoldsAndOldRequests(t *testing.T) {
	head := sha(7)[:9]
	jobs := map[string]v3.ImportedJob{
		"o/a#1": {Hold: true},
		"o/a#2": {Head: sha(8)[:9], Finalized: true, Commands: []v3.ImportedCommand{{Reviewer: "codex", Head: sha(8)[:9], ID: 41, At: at(-20)}}, ReviewedHeads: []string{sha(8)[:9]}},
		"o/a#9": {Hold: true, Head: head, Commands: []v3.ImportedCommand{{Reviewer: "codex", Head: head, ID: 42, At: at(-10)}}},
	}
	a := newJournal(t, "o/a", jobs, v3.Rule{ID: "v2-1-1", Reviewers: required("codex")})
	a.see(1, 6)
	a.see(2, 8)
	hist := none()
	hist.Holds = map[string]string{"o/a#1": "waiting on the API", "o/a#9": "not yet"}
	hist.Outages = []v3.Outage{{Reviewer: "greptile", Owner: "o", Since: at(-5), Manual: true, Means: "marked out by hand"}}
	_, after := join(t, hist, a)
	if hold := after.Jobs["o/a#1"].Hold; hold != "waiting on the API" {
		t.Fatalf("the hold lost its reason: %q", hold)
	}
	// Nobody had looked at number 9 yet. It opens held, and already asked.
	b := &transferred{t: t, repo: "o/a", state: after, now: at(31)}
	b.see(9, 7)
	d, err := after.Why("o/a", 9, b.now)
	if err != nil || !strings.Contains(d.Reason, "not yet") {
		t.Fatalf("unseen hold: %+v, %v", d.Reason, err)
	}
	b.apply(v3.Event{Hold: &v3.Hold{Target: d.Pull.Target, Release: true}})
	if d, _ = after.Why("o/a", 9, b.now); d.Reviewers[0].Status != "requested" || after.NextCommand("codex", b.now) != nil {
		t.Fatalf("an old request is asked again: %+v", d.Reviewers)
	}
	if len(after.Outages()) != 1 {
		t.Fatalf("accounts: %+v", after.Outages())
	}
}

// Today the latest rule wins, in 3.0 the narrowest. What a repository rule
// had overridden must not come back.
func TestMergeKeepsWhatRulesDecide(t *testing.T) {
	optional := map[string]v3.Selection{"codex": {Mode: "optional"}}
	a := newJournal(t, "o/a", nil,
		v3.Rule{ID: "base", Reviewers: required("coderabbit", "codex"), Deadline: ref(v3.Duration(time.Hour))},
		v3.Rule{ID: "one", Scope: v3.Scope{PRs: []int{1}}, Reviewers: optional, Deadline: ref(v3.Duration(2 * time.Hour))},
		v3.Rule{ID: "all", Reviewers: map[string]v3.Selection{"codex": {Mode: "required", MustAnswer: true}}},
		v3.Rule{ID: "slow", Deadline: ref(v3.Duration(3 * time.Hour)), DeadlineFor: "coderabbit", OnTimeout: v3.TimeoutSkip},
		v3.Rule{ID: "two", Scope: v3.Scope{PRs: []int{2}}, MaxReviewRounds: ref(3)})
	b := newJournal(t, "o/b", nil, v3.Rule{ID: "base", Reviewers: required("codex"), MaxReviewRounds: ref(4)})
	for pr := 1; pr <= 3; pr++ {
		a.see(pr, pr)
	}
	b.see(1, 9)
	snap, _ := join(t, none(), a, b) // compares every decision
	ids := []string{}
	for _, r := range snap.Policy.Rules {
		ids = append(ids, r.ID)
	}
	// o/a needs neither of its own, it is what the default says.
	if want := []string{"reviewers", "limits", "slow", "reviewers-o.b", "limits-o.b", "one", "slow-2", "two"}; !slices.Equal(ids, want) {
		t.Fatalf("rules %v, want %v", ids, want)
	}
	if r := snap.Policy.Rules[5]; len(r.Reviewers) != 0 || *r.Deadline != v3.Duration(2*time.Hour) {
		t.Fatalf("an overridden choice came back: %+v", r)
	}
}

func TestMergeRefusals(t *testing.T) {
	rule := func() v3.Rule { return v3.Rule{ID: "base", Reviewers: required("codex")} }
	try := func(set func(*Settings), journals ...*transferred) error {
		s, sources := settings(journals...), []Source{}
		if set != nil {
			set(s)
		}
		for _, j := range journals {
			sources = append(sources, j.source())
		}
		_, err := Merge(sources, s, none(), at(30))
		return err
	}
	fixing := newJournal(t, "o/a", nil, rule())
	target := fixing.see(1, 1, v3.Review{Request: v3.Request{Reviewer: "codex"}, Result: "findings", Findings: []v3.Finding{{ID: "f", Title: "x", Head: sha(1)}}})
	fixing.apply(v3.Event{Work: &v3.WorkEvent{Target: target, Action: "claim", Host: "box", Runner: "t3"}})
	// Launched, and nobody knows the thread yet. Its title has this number.
	launched := newJournal(t, "o/b", nil, rule())
	target = launched.see(1, 1, v3.Review{Request: v3.Request{Reviewer: "codex"}, Result: "findings", Findings: []v3.Finding{{ID: "f", Title: "x", Head: sha(1)}}})
	number := launched.apply(v3.Event{Work: &v3.WorkEvent{Target: target, Action: "claim", Host: "box", Runner: "t3"}})
	launched.apply(v3.Event{Work: &v3.WorkEvent{Target: target, Action: "start", Host: "box", Receipt: number, ProjectID: "project"}})
	inverted := newJournal(t, "o/a", nil, rule(),
		v3.Rule{ID: "pr", Scope: v3.Scope{PRs: []int{1}}, Reviewers: required("greptile")},
		v3.Rule{ID: "label", Scope: v3.Scope{Label: "docs"}, Reviewers: map[string]v3.Selection{"greptile": {Mode: "off"}}})
	replaced := newJournal(t, "o/a", nil, rule(),
		v3.Rule{ID: "pr", Scope: v3.Scope{PRs: []int{1}}, Reviewers: required("bugbot")},
		v3.Rule{ID: "label", Scope: v3.Scope{Label: "docs"}, Reviewers: required("greptile"), Only: true})
	other := newJournal(t, "o/b", nil, rule())
	custom := other.state.Policy.Reviewers["codex"]
	custom.Login = "impostor[bot]"
	impostor := newJournal(t, "o/b", nil, rule())
	impostor.state.Policy.Reviewers = maps.Clone(impostor.state.Policy.Reviewers)
	impostor.state.Policy.Reviewers["codex"] = custom
	for want, err := range map[string]error{
		"settle work receipt": try(nil, fixing),
		fmt.Sprintf("settle work receipt %d on o/b#1", number): try(nil, newJournal(t, "o/a", nil, rule()), launched),
		"would not in 3.0": try(nil, inverted),
		"rule label":       try(nil, replaced),
		"include that journal": try(func(s *Settings) {
			s.Transferred["o/c"] = "v3-c"
			s.Repos = append(s.Repos, v3.RepoSettings{Repo: "o/c"})
		}, other),
		"no longer belongs":   try(func(s *Settings) { s.Transferred["o/b"] = "v3-later" }, other),
		"somebody else":       try(nil, impostor),
		"was not transferred": func() error { _, err := Merge([]Source{{"x", v3.New()}}, settings(), none(), at(30)); return err }(),
		"is in both":          try(nil, other, other),
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

// Sol reproduced each of these against the first version: the comparison saw
// no difference, and the new journal then did something the old would not.
func TestMergeDoesNotLoseWhatComparingCannotShow(t *testing.T) {
	codex := func() v3.Rule { return v3.Rule{ID: "base", Reviewers: required("codex")} }
	first := func(t *testing.T, after *v3.State, repo string, pr, head int) (*transferred, v3.Decision) {
		j := &transferred{t: t, repo: repo, state: after, now: at(31)}
		j.see(pr, head)
		d, err := after.Why(repo, pr, j.now)
		if err != nil {
			t.Fatal(err)
		}
		return j, d
	}
	t.Run("an account only a journal knows is out", func(t *testing.T) {
		a := newJournal(t, "o/a", nil, codex())
		a.apply(v3.Event{Outage: &v3.Outage{Reviewer: "codex", Owner: "o", Since: at(0), Manual: true, Means: "no credits"}})
		_, after := join(t, none(), a)
		if j, d := first(t, after, "o/a", 1, 1); after.NextCommand("codex", j.now) != nil || d.Reviewers[0].Status != "unavailable" {
			t.Fatalf("asks a reviewer without credits: %+v", d.Reviewers)
		}
	})
	t.Run("2.x saw that account answer since", func(t *testing.T) {
		a := newJournal(t, "o/a", nil, codex())
		a.apply(v3.Event{Outage: &v3.Outage{Reviewer: "codex", Owner: "o", Since: at(0), Means: "no credits"}})
		hist := none()
		hist.InService["codex/o"] = at(20)
		snap, err := Merge([]Source{a.source()}, settings(a), hist, at(30))
		// Only a recorded return retires what was asked before it.
		if err != nil || len(snap.Outages) != 0 || len(snap.Returns) != 0 {
			t.Fatalf("outages %+v, returns %+v, %v", snap.Outages, snap.Returns, err)
		}
		hist.InService["codex/o"] = at(0).Add(-time.Minute)
		if snap, err = Merge([]Source{a.source()}, settings(a), hist, at(30)); err != nil || len(snap.Outages) != 1 {
			t.Fatalf("an older answer ended the outage: %+v, %v", snap.Outages, err)
		}
	})
	t.Run("another journal saw that account answer since", func(t *testing.T) {
		a, b := newJournal(t, "o/a", nil, codex()), newJournal(t, "o/b", nil, codex())
		a.apply(v3.Event{Outage: &v3.Outage{Reviewer: "codex", Owner: "o", Since: at(0), Means: "no credits"}})
		b.now = at(10)
		b.see(1, 1, v3.Review{Request: v3.Request{Reviewer: "codex"}, Result: "clean"})
		snap, err := Merge([]Source{a.source(), b.source()}, settings(a, b), none(), at(30))
		if err != nil || len(snap.Outages) != 0 || len(snap.Returns) != 0 {
			t.Fatalf("outages %+v, returns %+v, %v", snap.Outages, snap.Returns, err)
		}
	})
	t.Run("or on an earlier commit", func(t *testing.T) {
		a, b := newJournal(t, "o/a", nil, codex()), newJournal(t, "o/b", nil, codex())
		a.apply(v3.Event{Outage: &v3.Outage{Reviewer: "codex", Owner: "o", Since: at(0), Means: "no credits"}})
		b.see(1, 1)
		b.now = at(15)
		p := b.state.Jobs["o/b#1"].Pull
		p.Prior = map[string]v3.Witness{"codex": {Head: sha(9), Observed: at(10)}}
		b.apply(v3.Event{Snapshot: true, Pull: &p})
		snap, err := Merge([]Source{a.source(), b.source()}, settings(a, b), none(), at(30))
		if err != nil || len(snap.Outages) != 0 || len(snap.Returns) != 0 {
			t.Fatalf("outages %+v, returns %+v, %v", snap.Outages, snap.Returns, err)
		}
	})
	t.Run("a request the metered reviewer turned down", func(t *testing.T) {
		head := sha(1)[:9]
		job := func() map[string]v3.ImportedJob {
			return map[string]v3.ImportedJob{"o/a#1": {Head: head, Queued: true, Sequence: 1, RetryAt: at(35), Commands: []v3.ImportedCommand{{Reviewer: "coderabbit", Head: head, ID: 7, At: at(-2)}}}}
		}
		set, hist := settings(), none()
		set.Repos, set.Default.Reviewers = []v3.RepoSettings{{Repo: "o/a"}}, required("coderabbit")
		hist.Jobs = job()
		a := newJournal(t, "o/a", job(), v3.Rule{ID: "base", Reviewers: required("coderabbit")})
		for name, merge := range map[string]func() (*v3.Snapshot, error){
			"by 2.x":        func() (*v3.Snapshot, error) { return Merge(nil, set, hist, at(30)) },
			"by a transfer": func() (*v3.Snapshot, error) { return Merge([]Source{a.source()}, settings(a), none(), at(30)) },
		} {
			snap, err := merge()
			if err != nil {
				t.Fatal(name, err)
			}
			after, err := snap.Restore()
			if err != nil {
				t.Fatal(name, err)
			}
			first(t, after, "o/a", 1, 1)
			if next := after.NextCommand("coderabbit", at(36)); next == nil {
				d, _ := after.Why("o/a", 1, at(36))
				t.Errorf("%s: never asked again, %+v", name, d.Reviewers)
			}
			if !after.AlreadyPosted("o/a#1", 7) {
				t.Errorf("%s: forgot that it was sent", name)
			}
		}
	})
	t.Run("a reviewer that answers once per pull request", func(t *testing.T) {
		set, hist := settings(), none()
		set.Repos = []v3.RepoSettings{{Repo: "o/a"}}
		set.Default.Reviewers = map[string]v3.Selection{"codex": {Mode: "required", MustAnswer: true, Once: true}}
		hist.Jobs["o/a#1"] = v3.ImportedJob{Answered: map[string]v3.Witness{"codex": {Head: "an earlier commit", Observed: at(5)}}}
		snap, err := Merge(nil, set, hist, at(30))
		if err != nil {
			t.Fatal(err)
		}
		after, err := snap.Restore()
		if err != nil {
			t.Fatal(err)
		}
		if j, d := first(t, after, "o/a", 1, 1); after.NextCommand("codex", j.now) != nil || d.Reviewers[0].Status != "answered_once" {
			t.Fatalf("asks for a second review: %+v", d.Reviewers)
		}
		if j, _ := first(t, after, "o/a", 2, 2); after.NextCommand("codex", j.now) == nil {
			t.Fatal("no review on another pull request")
		}
	})
	t.Run("a hold behind a post left half done", func(t *testing.T) {
		set, hist := settings(), none()
		set.Repos = []v3.RepoSettings{{Repo: "o/a"}}
		hist.Jobs["o/a#1"] = v3.ImportedJob{Hold: true, HoldReason: "waiting on the API", Uncertain: true}
		snap, err := Merge(nil, set, hist, at(30))
		if err != nil {
			t.Fatal(err)
		}
		after, err := snap.Restore()
		if err != nil {
			t.Fatal(err)
		}
		j, d := first(t, after, "o/a", 1, 1)
		target := d.Pull.Target
		if after.Jobs["o/a#1"].Hold != v3.ImportedCommandHold {
			t.Fatalf("held for %q", after.Jobs["o/a#1"].Hold)
		}
		if after.NeedsV2Refresh("o/a#1") {
			j.apply(v3.Event{Hold: &v3.Hold{Target: target, Reason: v3.ImportedCommandHold, ReconciledV2: true}})
			j.see(1, 1)
		}
		if after.Jobs["o/a#1"].Hold != v3.ImportedCommandHold {
			t.Fatalf("the check was skipped: %q", after.Jobs["o/a#1"].Hold)
		}
		j.apply(v3.Event{Hold: &v3.Hold{Target: target, Reason: "verified", ReconciledV2: true}})
		if why := after.Jobs["o/a#1"].Hold; why != "waiting on the API" {
			t.Fatalf("the operator's hold became %q", why)
		}
	})
	t.Run("repositories reviewed through their owner", func(t *testing.T) {
		a := newJournal(t, "o/a", nil, codex())
		b := newJournal(t, "o/b", nil, codex())
		set := settings(a, b)
		set.Owners = []string{"o"}
		snap, err := Merge([]Source{a.source(), b.source()}, set, none(), at(30))
		if err != nil {
			t.Fatal(err)
		}
		after, err := snap.Restore()
		if err != nil {
			t.Fatal(err)
		}
		found := &transferred{t: t, repo: "o/new", state: after, now: at(30)}
		found.apply(v3.Event{Repo: &v3.RepoRecord{Repo: "o/new"}})
		if _, d := first(t, after, "o/new", 1, 1); d.Deadline != nil {
			t.Fatalf("2.x waits for as long as it takes, now until %v", d.Deadline)
		}
		if _, d := first(t, after, "o/a", 1, 1); d.Deadline == nil {
			t.Fatal("a transferred repository lost its deadline")
		}
	})
	t.Run("a rule that replaced the reviewers", func(t *testing.T) {
		only := codex()
		only.ID, only.Only = "only", true
		narrow := v3.Rule{ID: "docs", Scope: v3.Scope{PRs: []int{1}}, Reviewers: required("greptile")}
		a := newJournal(t, "o/a", nil, v3.Rule{ID: "base", Reviewers: required("coderabbit", "codex")}, narrow, only)
		b := newJournal(t, "o/b", nil, v3.Rule{ID: "base", Reviewers: required("coderabbit", "codex")},
			v3.Rule{ID: "one", Scope: v3.Scope{PRs: []int{1}}, Reviewers: required("codex"), Only: true}, v3.Rule{ID: "late", Reviewers: required("greptile")})
		for pr := 1; pr <= 2; pr++ {
			a.see(pr, pr)
			b.see(pr, pr+10)
		}
		join(t, none(), a, b) // compares every decision
	})
	t.Run("a slot another journal has", func(t *testing.T) {
		rabbit := func() v3.Rule { return v3.Rule{ID: "base", Reviewers: required("coderabbit")} }
		a, b := newJournal(t, "o/a", nil, rabbit()), newJournal(t, "o/b", nil, rabbit())
		a.now = at(20)
		a.ask(a.see(1, 1), "coderabbit", 100)
		b.see(1, 2)
		_, after := join(t, none(), a, b) // nothing may count as a change
		if d, err := after.Why("o/b", 1, at(30)); err != nil || d.Reviewers[0].Status != "capacity" {
			t.Fatalf("%+v, %v", d.Reviewers, err)
		}
	})
	t.Run("a weekly allowance that is used up", func(t *testing.T) {
		a := newJournal(t, "o/a", nil, v3.Rule{ID: "base", Reviewers: required("coderabbit")})
		a.state.Imported.WeeklyLimit = ref(1)
		snap, err := a.state.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		snap.WeeklyFires = []time.Time{at(-60)}
		if a.state, err = snap.Restore(); err != nil {
			t.Fatal(err)
		}
		_, after := join(t, none(), a)
		if j, _ := first(t, after, "o/a", 1, 1); after.NextCommand("coderabbit", j.now) != nil || after.NextCommand("coderabbit", at(-60).Add(7*24*time.Hour+time.Minute)) == nil {
			t.Fatal("the allowance opened too early or never")
		}
	})
	t.Run("a reviewer somebody switched off", func(t *testing.T) {
		rule := codex()
		rule.Reviewers["cubic"] = v3.Selection{Mode: "off"}
		a := newJournal(t, "o/a", nil, rule)
		snap, _ := join(t, none(), a)
		if (v3.Policy{Reviewers: snap.Policy.Reviewers, Rules: snap.Policy.Rules}).UnconfiguredOSS("o/a", at(31))["cubic"] != nil {
			t.Fatal("suggests a reviewer that was switched off")
		}
	})
	t.Run("one rule with a deadline and a budget", func(t *testing.T) {
		rule := codex()
		rule.BudgetCents, rule.Deadline, rule.DeadlineFor = ref(int64(50)), ref(v3.Duration(time.Hour)), "codex"
		snap, _ := join(t, none(), newJournal(t, "o/a", nil, rule))
		for _, r := range snap.Policy.Rules {
			if r.BudgetCents != nil && r.ID != "base" {
				t.Fatalf("the budget lost its name: %+v", r)
			}
		}
	})
}

// The catalog grows between releases, and hinting at a new bot asks nobody.
func TestMergeWithReviewersAddedSince(t *testing.T) {
	j := newJournal(t, "o/a", nil, v3.Rule{ID: "base", Reviewers: required("codex")})
	target := j.see(1, 1)
	j.state.Jobs[target.Key()].Pull.Public = true
	j.state.Policy.Reviewers = maps.Clone(j.state.Policy.Reviewers)
	known, added := v3.Reviewer{Login: "known[bot]", OSS: &v3.Eligibility{}}, v3.Reviewer{Login: "added[bot]", OSS: &v3.Eligibility{}}
	j.state.Policy.Reviewers["known"] = known
	set := settings(j)
	set.Reviewers["known"], set.Reviewers["added"] = known, added
	snap, err := Merge([]Source{j.source()}, set, none(), at(30))
	if err != nil {
		t.Fatal(err)
	}
	after, err := snap.Restore()
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := after.Why("o/a", 1, at(30)); !slices.Contains(d.Suggestions, "added") {
		t.Fatalf("no hint at the added reviewer: %v", d.Suggestions)
	}
	if changes := Compare([]Source{j.source()}, after, at(30)); len(changes) > 0 {
		t.Errorf("a new reviewer in the catalog: %+v", changes)
	}
	delete(after.Policy.Reviewers, "known")
	if changes := Compare([]Source{j.source()}, after, at(30)); len(changes) != 1 || changes[0].What != "suggestions" {
		t.Errorf("a hint that went away: %+v", changes)
	}
}

func TestMergeRefusesWhatWouldChange(t *testing.T) {
	codex := func(id string) v3.Rule { return v3.Rule{ID: id, Reviewers: required("codex")} }
	capped := func(repo string) *transferred {
		r := codex("cap")
		r.BudgetCents = ref(int64(20))
		return newJournal(t, repo, nil, r)
	}
	tidy := newJournal(t, "o/b", nil, codex("base"))
	custom := tidy.state.Policy.Reviewers["codex"]
	custom.Cleanup = "minimize"
	tidy.state.Policy.Reviewers = maps.Clone(tidy.state.Policy.Reviewers)
	tidy.state.Policy.Reviewers["codex"] = custom
	seen := newJournal(t, "o/a", nil, codex("base"))
	seen.see(1, 1)
	for want, tc := range map[string]struct {
		hist     func(*History)
		journals []*transferred
	}{
		"was told to hold o/a#1":       {func(h *History) { h.Holds["o/a#1"] = "maintenance" }, []*transferred{seen}},
		`budget "cap" is used in both`: {nil, []*transferred{capped("o/a"), capped("o/b")}},
		"another price or cleanup":     {nil, []*transferred{newJournal(t, "o/a", nil, codex("base")), tidy}},
		"holds the metered account":    {func(h *History) { h.PrimaryOwner = "v3-elsewhere" }, []*transferred{seen}},
	} {
		hist, sources := none(), []Source{}
		if tc.hist != nil {
			tc.hist(hist)
		}
		for _, j := range tc.journals {
			sources = append(sources, j.source())
		}
		if _, err := Merge(sources, settings(tc.journals...), hist, at(30)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	// The journal that holds the account may bring it along.
	hist := none()
	hist.PrimaryOwner = seen.state.Imported.FenceID
	if _, err := Merge([]Source{seen.source()}, settings(seen), hist, at(30)); err != nil {
		t.Error(err)
	}
}

// A crq-v3 writer only fixed where 2.x's switch was on, the handover allowed
// it and somebody had started the writer with --allow-autofix for it.
func TestMergeCarriesFixingWhereItWasAllowed(t *testing.T) {
	journals := []*transferred{}
	for _, repo := range []string{"o/fixed", "o/never-allowed", "o/handed-over-off"} {
		journals = append(journals, newJournal(t, repo, nil, v3.Rule{ID: "base", Reviewers: required("codex")}))
	}
	journals[2].state.Imported.AutofixDisabled = []string{"o/handed-over-off"}
	merge := func(change func(*Settings)) (*v3.Snapshot, error) {
		set, sources := settings(journals...), []Source{}
		set.Repos = append(set.Repos, v3.RepoSettings{Repo: "o/plain", Switches: v3.Switches{Autofix: true}}) // 2.x still has it
		change(set)
		for _, j := range journals {
			sources = append(sources, j.source())
		}
		return Merge(sources, set, none(), at(30))
	}
	snap, err := merge(func(s *Settings) { s.WriterAutofix = []string{"o/fixed"} })
	if err != nil {
		t.Fatal(err)
	}
	own := func(snap *v3.Snapshot) string {
		t.Helper()
		after, err := snap.Restore()
		if err != nil {
			t.Fatal(err)
		}
		var set []string
		for _, r := range after.Repos() {
			if want := r.Repo == "o/fixed" || r.Repo == "o/plain"; r.Autofix != want {
				t.Errorf("%s: fixing is %t", r.Repo, r.Autofix)
			}
			if record, _ := after.RepoRecord(r.Repo); len(record.Set()) > 0 {
				set = append(set, r.Repo)
			}
		}
		return strings.Join(set, " ")
	}
	if got := own(snap); got != "o/fixed o/plain" {
		t.Error("only these differ from what applies everywhere:", got)
	}
	// Under an owner whose repositories are fixed, the others are the exception.
	// 2.x had a switch of its own for o/plain, so that stays one.
	snap, err = merge(func(s *Settings) {
		s.WriterAutofix, s.Owners, s.AutofixDefault, s.OwnAutofix = []string{"o/fixed"}, []string{"o"}, true, map[string]bool{"o/plain": true}
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := own(snap); got != "o/handed-over-off o/never-allowed o/plain" {
		t.Error("wrong exceptions:", got)
	}
	for _, repo := range []string{"o/handed-over-off", "o/plain", "o/unknown"} {
		if _, err := merge(func(s *Settings) { s.WriterAutofix = []string{repo} }); err == nil || !strings.Contains(err.Error(), "--allow-autofix names "+repo) {
			t.Errorf("%s: %v", repo, err)
		}
	}
}

func TestMergeCarriesWholeOwners(t *testing.T) {
	set := settings()
	set.Owners, set.AutofixDefault, set.KeepRequests = []string{"o"}, true, true
	set.Excluded = map[string]string{"o/old": "archived", "p/else": "not ours", "o/paused": "archived", "p/paused": "archived"}
	set.OwnAutofix = map[string]bool{"o/old": true, "o/paused": false, "p/paused": false}
	snap, err := Merge(nil, set, none(), at(30))
	if err != nil {
		t.Fatal(err)
	}
	after, err := snap.Restore()
	if err != nil {
		t.Fatal(err)
	}
	if o := after.Owners(); len(o) != 1 || o[0].Repo != "o/*" || !*o[0].Autofix || len(after.Repos()) != 0 {
		t.Fatalf("owners %+v, repositories %+v", o, after.Repos())
	}
	if all, _ := after.RepoRecord(v3.Everywhere); all.KeepRequests == nil || !*all.KeepRequests {
		t.Fatal("2.x left its requests everywhere", all)
	}
	gone := after.RemovedRepos()
	if len(gone) != 3 || gone[0].Repo != "o/old" || gone[0].Reason != "archived" || gone[0].Autofix != nil {
		t.Fatalf("exclusions: %+v", gone)
	}
	for _, r := range gone[1:] {
		if r.Autofix == nil || *r.Autofix {
			t.Fatal("it would be fixed unattended if somebody added it", r)
		}
	}
}
