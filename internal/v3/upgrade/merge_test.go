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
		set.Repos = append(set.Repos, v3.RepoSettings{Repo: j.repo, Autofix: true})
	}
	return set
}

func none() *History {
	return &History{Jobs: map[string]v3.ImportedJob{}, Holds: map[string]string{}, Answered: map[string]time.Time{}, Noticed: map[string]time.Time{}, Primary: "coderabbit"}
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
	three := b.see(2, 3, v3.Review{Request: v3.Request{Reviewer: "codex"}, Result: "findings", Findings: []v3.Finding{{ID: "f1", Title: "wrong", Head: sha(3)}}},
		v3.Review{Request: v3.Request{Reviewer: "coderabbit"}, Result: "clean"})
	receipt := b.apply(v3.Event{Work: &v3.WorkEvent{Target: three, Action: "claim", Host: "agent-1", Runner: "manual", Lease: v3.Duration(v3.ManualLease), FixBase: sha(3)}})

	snap, after := join(t, none(), a, b)
	handoffs := map[uint64]v3.Request{}
	for _, c := range snap.Commands {
		handoffs[c.Handoff] = c.Request
	}
	if len(handoffs) != 2 || len(snap.Pending) != 2 {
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
	// o/a needs no rule of its own, it is what the default says.
	if want := []string{"default", "slow", "repo-o.b", "one", "slow-2", "two"}; !slices.Equal(ids, want) {
		t.Fatalf("rules %v, want %v", ids, want)
	}
	if r := snap.Policy.Rules[3]; len(r.Reviewers) != 0 || *r.Deadline != v3.Duration(2*time.Hour) {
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
	inverted := newJournal(t, "o/a", nil, rule(),
		v3.Rule{ID: "pr", Scope: v3.Scope{PRs: []int{1}}, Reviewers: required("greptile")},
		v3.Rule{ID: "label", Scope: v3.Scope{Label: "docs"}, Reviewers: map[string]v3.Selection{"greptile": {Mode: "off"}}})
	other := newJournal(t, "o/b", nil, rule())
	custom := other.state.Policy.Reviewers["codex"]
	custom.Login = "impostor[bot]"
	impostor := newJournal(t, "o/b", nil, rule())
	impostor.state.Policy.Reviewers = maps.Clone(impostor.state.Policy.Reviewers)
	impostor.state.Policy.Reviewers["codex"] = custom
	for want, err := range map[string]error{
		"settle work receipt": try(nil, fixing),
		"would not in 3.0":    try(nil, inverted),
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
