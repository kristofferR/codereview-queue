package v3

import (
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
)

func cancelOf(p Pull) Event  { return Event{Cancel: &Cancel{Target: p.Target}} }
func restartOf(p Pull) Event { return Event{Cancel: &Cancel{Target: p.Target, Undo: true}} }

// cancelled checks what holds as long as a round is: nobody is asked, nothing
// is approved, and it says so.
func cancelled(t *testing.T, s *State, p Pull) Decision {
	t.Helper()
	d := why(t, s, p.Target, s.Now, "blocked")
	if turn := s.Turn(d, s.Now); d.Reason != roundCancelled || turn.Turn != TurnYou || turn.Code != "round_cancelled" || turn.Since != d.CancelledAt ||
		d.DecisionPacket == nil || d.DecisionPacket.Kind != "round_cancelled" {
		t.Fatalf("%s, %+v", d.Reason, turn)
	}
	for name := range s.Policy.Reviewers {
		if next := s.NextCommand(name, s.Now.Add(24*time.Hour)); next != nil && next.Target == p.Target {
			t.Fatal("asks", name)
		}
		if next := s.Next(name, s.Now); next != nil && next.Target == p.Target {
			t.Fatal("offers it to", name)
		}
	}
	for _, person := range []bool{false, true} {
		if _, err := s.CheckMerge(Merge{Target: p.Target, Base: p.BaseBranch, Method: "squash", Person: person}, s.Now); err == nil {
			t.Fatal("merges what was not reviewed")
		}
	}
	return d
}

func TestACancelledRound(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Merge: new("squash")}}},
		set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate, "cubic": {Mode: "optional"}}}))
	other := p
	other.Repo, other.HeadRepo, other.PR = "o/two", "o/two", 2
	j.record(set(Rule{ID: "two", Scope: Scope{Repo: "o/two"}, Reviewers: map[string]Selection{"rabbit": gate}}), Event{Pull: &other, Snapshot: true})
	j.ask(p, "rabbit")
	j.ask(p, "codex")
	j.at = 5 * time.Minute
	j.record(Event{Tick: true})
	if j.s.NextCommand("rabbit", j.s.Now) != nil {
		t.Fatal("it has one slot")
	}
	j.record(cancelOf(p))
	for _, s := range j.both() {
		d := cancelled(t, s, p)
		if reviewer(d, "rabbit").Status != "requested" || reviewer(d, "cubic").Status != "cancelled" || d.RecheckAt != nil {
			t.Fatalf("%+v, again at %v", d.Reviewers, d.RecheckAt)
		}
		if next := s.NextCommand("rabbit", s.Now); next == nil || next.Target != other.Target || s.Busy("rabbit", s.Now) != 0 {
			t.Fatal("the slot is not free for the next one", next)
		}
		if len(s.PendingReviews()) != 2 {
			t.Fatal("forgot what was sent", s.PendingReviews())
		}
	}
	j.refuses(cancelOf(p), "cancelled already")

	// An answer that still comes counts, and approves nothing.
	clean := Review{Request: Request{p.Target, "codex"}, Result: "clean", Observed: j.s.Now}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{clean}})
	for _, s := range j.both() {
		if d := cancelled(t, s, p); reviewer(d, "codex").Status != "clean" {
			t.Fatalf("%+v", d.Reviewers)
		}
	}
	// Nor does it hide what is found.
	found := Review{Request: Request{p.Target, "rabbit"}, Result: "findings", Observed: j.s.Now, Findings: []Finding{{ID: "f1", Title: "Wrong", Head: p.Head}}}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{clean, found}})
	for _, s := range j.both() {
		d := why(t, s, p.Target, s.Now, "fix")
		if turn := s.Turn(d, s.Now); turn.Code != "findings" || len(d.Findings) != 1 || d.CancelledAt.IsZero() {
			t.Fatalf("%+v", turn)
		}
	}
	// Going on, everybody has answered by now. Dismissing it asks for a fresh
	// pass, but not before the round goes on.
	j.record(Event{Resolve: &Resolution{Target: p.Target, ID: "f1", Reason: "intended"}})
	for _, s := range j.both() {
		cancelled(t, s, p)
	}
	j.record(restartOf(p))
	for _, s := range j.both() {
		if why(t, s, p.Target, s.Now, "review"); s.NextCommand("codex", s.Now) == nil {
			t.Fatal("the fresh pass after a dismissal is owed")
		}
	}
	j.refuses(restartOf(p), "was not cancelled")
}

// Everybody who has to answer has, in the meantime.
func TestRestartingAFinishedRound(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Merge: new("squash")}}}, Event{Pull: &p, Snapshot: true})
	j.ask(p, "codex")
	j.record(cancelOf(p))
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: j.s.Now}}})
	cancelled(t, j.s, p)
	if j.s.NextMerge(anyPull, j.s.Now) != nil {
		t.Fatal("merges it by itself")
	}
	j.record(restartOf(p))
	for _, s := range j.both() {
		if why(t, s, p.Target, s.Now, "done"); s.NextCommand("codex", s.Now) != nil {
			t.Fatal("asks again")
		}
	}
	j.refuses(cancelOf(p), "no review round is open")
}

// A request that was sent for this commit stays sent.
func TestARestartSendsNothingTwice(t *testing.T) {
	j, p := nativeJournal(t)
	half, day := Duration(30*time.Minute), Duration(24*time.Hour)
	j.record(Event{ReviewerEdit: &ReviewerEdit{Name: "assistant", Set: Reviewer{Login: dialect.CodexBotLogin, Command: "@codex review"}}},
		set(Rule{ID: "one", Scope: Scope{Repo: "o/r"}, Only: true, Reviewers: map[string]Selection{"assistant": gate, "rabbit": gate, "cubic": gate}, Deadline: &day}),
		set(Rule{ID: "soon", Scope: Scope{Repo: "o/r"}, Deadline: &half, DeadlineFor: "cubic", OnTimeout: TimeoutSkip}), Event{Pull: &p, Snapshot: true})
	sent := j.ask(p, "assistant")
	j.ask(p, "rabbit")
	if j.s.NextCommand("assistant", sent.Add(time.Hour)) == nil {
		t.Fatal("this reviewer's silence means nothing, so the test does not either")
	}
	j.at = time.Hour // the limit of cubic has passed, and starts over as well
	j.record(cancelOf(p))
	j.at = 30 * time.Hour // and now the others' would have
	j.record(Event{Tick: true})
	cancelled(t, j.s, p)
	j.record(restartOf(p))
	for _, s := range j.both() {
		d := why(t, s, p.Target, s.Now, "review")
		for _, name := range []string{"assistant", "rabbit"} {
			if r := reviewer(d, name); r.Status != "requested" || r.Deadline == nil || !r.Deadline.Equal(s.Now.Add(24*time.Hour)) {
				t.Fatalf("%+v", r)
			}
			for hours := range 24 {
				if s.NextCommand(name, s.Now.Add(time.Duration(hours)*time.Hour)) != nil {
					t.Fatal("asks", name, "again")
				}
			}
		}
		if reviewer(d, "cubic").Status != "ready" || s.NextCommand("cubic", s.Now) == nil {
			t.Fatalf("it was never asked: %+v", reviewer(d, "cubic"))
		}
		if _, err := s.CanAsk(Request{p.Target, "rabbit"}, s.Now); err != nil {
			t.Fatal("a person can still ask for it once more", err)
		}
	}
}

// A bot that did not react to two requests is still somebody the round waits for.
func TestCancellingASilentReview(t *testing.T) {
	j, p := nativeJournal(t)
	never := Duration(0)
	j.record(Event{ReviewerEdit: &ReviewerEdit{Name: "assistant", Set: Reviewer{Login: dialect.CodexBotLogin, Command: "@codex review"}}},
		set(Rule{ID: "one", Scope: Scope{Repo: "o/r"}, Only: true, Reviewers: map[string]Selection{"assistant": gate}, Deadline: &never}), Event{Pull: &p, Snapshot: true})
	j.ask(p, "assistant")
	j.at = 20 * time.Minute
	j.record(Event{Tick: true})
	j.ask(p, "assistant") // by itself, once
	retry := j.s.Seq - 1
	j.at = 40 * time.Minute
	j.record(Event{Tick: true})
	j.record(Event{Pull: &p, Snapshot: true, ReadStartedAt: j.s.Now, Ack: &CommandAck{Handoff: retry}})
	if d := why(t, j.s, p.Target, j.s.Now, "blocked"); j.s.Turn(d, j.s.Now).Code != "reviewer_silent" {
		t.Fatal(d.Reason)
	}
	j.record(cancelOf(p))
	for _, s := range j.both() {
		cancelled(t, s, p)
	}
	j.record(restartOf(p))
	if j.s.NextCommand("assistant", j.s.Now.Add(time.Hour)) != nil {
		t.Fatal("a third request")
	}
}

func TestCancellingWhatIsAboutToBeSent(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(Event{Reserve: &Request{p.Target, "codex"}})
	id := j.s.Seq
	if err := j.s.CanDeliver(id, j.s.Now); err != nil {
		t.Fatal(err)
	}
	j.record(cancelOf(p))
	if j.s.CanDeliver(id, j.s.Now) == nil {
		t.Fatal("sends it all the same")
	}
	refused := Event{Delivery: &Delivery{Status: "blocked", Handoff: id, Reason: "changed"}}
	j.record(refused, restartOf(p))
	if next := j.s.NextCommand("codex", j.s.Now); next == nil {
		t.Fatal("it was never sent, and the round goes on")
	}
	// Or it had just left.
	j.record(Event{Reserve: &Request{p.Target, "codex"}})
	id = j.s.Seq
	j.record(cancelOf(p), Event{Delivery: &Delivery{Status: "posted", Handoff: id, CommentID: 9, CreatedAt: j.s.Now.Add(time.Second), Actor: "me"}})
	for _, s := range j.both() {
		if cancelled(t, s, p); s.Busy("codex", s.Now) != 0 {
			t.Fatal("holds a slot nobody waits for")
		}
	}
	j.record(restartOf(p))
	if j.s.NextCommand("codex", j.s.Now.Add(time.Hour)) != nil {
		t.Fatal("sent twice")
	}
}

// The reply to a request was lost, and its comment is found only after the
// round was cancelled, or taken up again.
func TestCancellingALostRequest(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		j, p := nativeJournal(t)
		j.record(Event{ReviewerEdit: &ReviewerEdit{Name: "assistant", Set: Reviewer{Login: dialect.CodexBotLogin, Command: "@codex review"}}},
			set(Rule{ID: "one", Scope: Scope{Repo: "o/r"}, Only: true, Reviewers: map[string]Selection{"assistant": gate}}), Event{Pull: &p, Snapshot: true})
		j.record(Event{Reserve: &Request{p.Target, "assistant"}})
		id, sent := j.s.Seq, j.s.Now.Add(time.Second)
		j.record(Event{Delivery: &Delivery{Status: "uncertain", Handoff: id, Reason: "lost reply"}}, cancelOf(p))
		for _, s := range j.both() {
			cancelled(t, s, p)
		}
		if restarted {
			j.record(restartOf(p))
			for _, s := range j.both() {
				if d := why(t, s, p.Target, s.Now, "wait"); s.Turn(d, s.Now.Add(time.Hour)).Code != "settling" {
					t.Fatal(d.Reason)
				}
			}
		}
		j.record(Event{Delivery: &Delivery{Status: "adopted", Handoff: id, CommentID: 9, CreatedAt: sent, Actor: "me"}})
		if !restarted {
			j.record(restartOf(p))
		}
		for _, s := range j.both() {
			if d := why(t, s, p.Target, s.Now, "wait"); reviewer(d, "assistant").Status != "requested" || s.Busy("assistant", s.Now) != 0 {
				t.Fatalf("%+v", d.Reviewers)
			}
			for minutes := range 60 {
				if s.NextCommand("assistant", s.Now.Add(time.Duration(minutes)*time.Minute)) != nil {
					t.Fatal("sent twice")
				}
			}
		}
	}
}

// What was answered while nobody waited is no later than the rest.
func TestAnAnswerDuringACancellation(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": gate}}))
	j.ask(p, "codex")
	j.at = 5 * time.Minute
	j.record(cancelOf(p))
	j.at = 5 * time.Hour // it had half an hour
	short := Duration(3 * time.Minute)
	j.record(set(Rule{ID: "short", Scope: Scope{Repo: "o/r"}, Deadline: &short}))
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: j.s.Now}}}, restartOf(p))
	for _, s := range j.both() {
		d := why(t, s, p.Target, s.Now, "review")
		if reviewer(d, "codex").Status != "clean" || s.NextCommand("codex", s.Now) != nil || s.NextCommand("cubic", s.Now) == nil {
			t.Fatalf("%+v", d.Reviewers)
		}
	}
}

// A review that missed its limit may still come.
func TestCancellingALateReview(t *testing.T) {
	for _, silent := range []bool{true, false} {
		j, p := nativeJournal(t)
		half := Duration(30 * time.Minute)
		j.record(set(Rule{ID: "one", Scope: Scope{Repo: "o/r"}, Only: true, Reviewers: map[string]Selection{"rabbit": gate}, Deadline: &half, OnTimeout: TimeoutHalt}))
		if silent {
			j.ask(p, "rabbit")
		} else { // it came by itself
			j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "rabbit"}, Result: "running", Observed: j.s.Now}}})
		}
		j.at = time.Hour
		j.record(Event{Tick: true})
		if d := why(t, j.s, p.Target, j.s.Now, "blocked"); j.s.Turn(d, j.s.Now).Code != "reviewer_late" {
			t.Fatal(d.Reason)
		}
		j.record(cancelOf(p))
		for _, s := range j.both() {
			cancelled(t, s, p)
		}
	}
}

func TestCancellingALateLostRequest(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate}}), Event{Pull: &p, Snapshot: true})
	j.record(Event{Reserve: &Request{p.Target, "rabbit"}})
	j.record(Event{Delivery: &Delivery{Status: "uncertain", Handoff: j.s.Seq, Reason: "lost reply"}})
	j.at = time.Hour // both limits have passed
	j.record(Event{Tick: true})
	j.record(cancelOf(p))
	for _, s := range j.both() {
		cancelled(t, s, p)
	}
	// Whether it was asked does not matter to whoever fixes what another found.
	found := Review{Request: Request{p.Target, "codex"}, Result: "findings", Observed: j.s.Now, Findings: []Finding{{ID: "f1", Title: "Wrong", Head: p.Head}}}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{found}})
	for _, s := range j.both() {
		if d := why(t, s, p.Target, s.Now, "fix"); s.Turn(d, s.Now).Code != "findings" {
			t.Fatal(s.Turn(d, s.Now))
		}
	}
	j.record(Event{Work: &WorkEvent{Target: p.Target, Action: "claim", Host: "agent-1", Runner: "manual", Lease: Duration(ManualLease), FixBase: p.Head}})
}

// Its base moves on. An update of the branch would start another round.
func TestACancelledRoundBehindItsBase(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(cancelOf(p))
	p.Behind, p.Merge = true, "fix"
	j.record(Event{Pull: &p, Snapshot: true})
	for _, s := range j.both() {
		cancelled(t, s, p)
	}
	j.record(restartOf(p))
	why(t, j.s, p.Target, j.s.Now, "fix")
	j.record(cancelOf(p)) // so can one that is behind already

	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Commands: new(true)}}}, Event{Tick: true})
	j.record(Event{PRCommand: &PRCommand{Target: p.Target, CommentID: 1, CreatedAt: j.s.Now, Author: "alex", Name: CommandReview}})
	why(t, j.s, p.Target, j.s.Now, "fix")
}

// Whatever happens below it in its stack, nobody waits for that either.
func TestACancelledLayer(t *testing.T) {
	j, below := nativeJournal(t)
	below.Stack, below.StackBase = "4", "main"
	p := below
	p.PR, p.Head, p.Branch, p.BaseBranch, p.BaseHead = 2, strings.Repeat("2", 40), "above", below.Branch, below.Head
	j.record(Event{Pull: &below, Snapshot: true}, Event{Pull: &p, Snapshot: true}, cancelOf(p))
	below.Behind, below.Merge = true, "fix"
	j.record(Event{Pull: &below, Snapshot: true})
	for _, s := range j.both() {
		cancelled(t, s, p)
	}
	j.record(restartOf(p))
	if d := why(t, j.s, p.Target, j.s.Now, "wait"); j.s.Turn(d, j.s.Now).Code != "stack_parent" {
		t.Fatal(d.Reason)
	}

	below.Behind, below.Merge = false, "ready"
	found := Review{Request: Request{below.Target, "codex"}, Result: "findings", Observed: j.s.Now, Findings: []Finding{{ID: "f1", Title: "Wrong", Head: below.Head}}}
	j.record(cancelOf(p), Event{Pull: &below, Snapshot: true, Reviews: []Review{found}})
	j.record(Event{Work: &WorkEvent{Target: below.Target, Action: "claim", Host: "agent-1", Runner: "manual", Lease: Duration(ManualLease), FixBase: below.Head}})
	for _, s := range j.both() {
		cancelled(t, s, p)
	}
	// There may be a newer commit, so whoever asks waits for GitHub, also after
	// that claim ran out.
	j.record(Event{Invalidate: []Target{p.Target}})
	if d := why(t, j.s, p.Target, j.s.Now.Add(24*time.Hour), "wait"); !strings.Contains(d.Reason, "observation") {
		t.Fatal(d.Reason)
	}
	j.record(Event{Pull: &p, Snapshot: true})
	cancelled(t, j.s, p)
	j.record(restartOf(p))
	if d := why(t, j.s, p.Target, j.s.Now, "wait"); j.s.Turn(d, j.s.Now).Code != "stack_fix" {
		t.Fatal(d.Reason)
	}
}

// What the fresh pass found was dismissed as well.
func TestCancellingADispute(t *testing.T) {
	j, p := nativeJournal(t)
	dismissed := func(id string) {
		found := Review{Request: Request{p.Target, "codex"}, Result: "findings", Observed: j.s.Now, Findings: []Finding{{ID: id, Title: "Wrong", Head: p.Head}}}
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{found}}, Event{Resolve: &Resolution{Target: p.Target, ID: id, Reason: "intended"}})
	}
	dismissed("f1")
	j.ask(p, "codex")
	j.record(cancelOf(p))
	dismissed("f2")
	for _, s := range j.both() {
		cancelled(t, s, p)
	}
	j.record(restartOf(p))
	if d := why(t, j.s, p.Target, j.s.Now, "blocked"); j.s.Turn(d, j.s.Now).Code != "disputed_findings" {
		t.Fatal(d.Reason)
	}
}

func TestAPushEndsACancellation(t *testing.T) {
	j, p := nativeJournal(t)
	old := p
	j.record(cancelOf(p))
	p.Head = strings.Repeat("e", 40)
	j.record(Event{Pull: &p, Snapshot: true})
	for _, s := range j.both() {
		if d := why(t, s, p.Target, s.Now, "review"); !d.CancelledAt.IsZero() || s.NextCommand("codex", s.Now) == nil {
			t.Fatalf("%+v", d.Reviewers)
		}
	}
	j.record(Event{Pull: &old, Snapshot: true}) // it was for that commit
	for _, s := range j.both() {
		cancelled(t, s, old)
	}
}

// One pass or not, a dismissal does not finish a cancelled round.
func TestACancelledOnePass(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(set(Rule{ID: "one", Scope: Scope{Repo: "o/r"}, OnePass: new(true), Reviewers: map[string]Selection{"cubic": gate}}))
	j.record(cancelOf(p))
	found := Review{Request: Request{p.Target, "codex"}, Result: "findings", Observed: j.s.Now, Findings: []Finding{{ID: "f1", Title: "Wrong", Head: p.Head}}}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{found}}, Event{Resolve: &Resolution{Target: p.Target, ID: "f1", Reason: "intended"}})
	for _, s := range j.both() {
		cancelled(t, s, p)
	}
	j.record(restartOf(p))
	for _, s := range j.both() {
		if why(t, s, p.Target, s.Now, "review"); s.NextCommand("codex", s.Now) != nil || s.NextCommand("cubic", s.Now) == nil {
			t.Fatal("one pass is one answer from each")
		}
	}
}

func TestWhatCannotBeCancelled(t *testing.T) {
	done := func(p Pull) Event { return Event{Pull: &p, Snapshot: true, Reviews: reviewed(p)} }
	for name, tc := range map[string]struct {
		play func(*journal, *Pull)
		want string
	}{
		"a finished round": {func(j *journal, p *Pull) { j.record(done(*p)) }, "no review round is open"},
		"a draft":          {func(j *journal, p *Pull) { p.Draft = true; j.record(Event{Pull: p, Snapshot: true}) }, "no review round is open"},
		"another commit": {func(j *journal, p *Pull) {
			next := *p
			next.Head = strings.Repeat("e", 40)
			j.record(Event{Pull: &next, Snapshot: true})
		}, "another commit"},
		"a merge": {func(j *journal, p *Pull) {
			j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Merge: new("squash")}}}, done(*p))
			m := mergeOf(*p)
			j.record(Event{Merge: &m})
		}, "being merged"},
	} {
		t.Run(name, func(t *testing.T) {
			j, p := nativeJournal(t)
			tc.play(j, &p)
			j.refuses(cancelOf(p), tc.want)
		})
	}
	j, p := nativeJournal(t)
	if j.s.Check(Event{At: j.s.Now, Version: 28, Cancel: &Cancel{Target: p.Target}}) == nil {
		t.Fatal("an older record cancels")
	}
	// Somebody pushes to its stack right now, so its commit is about to change.
	below := p
	below.PR, below.Branch, p.Stack, below.Stack = 9, "below", "7", "7"
	j.record(Event{Pull: &below, Snapshot: true}, Event{Pull: &p, Snapshot: true})
	j.s.Jobs[below.Key()].Work = &Work{Target: below.Target, Runner: "t3", PublishUntil: j.s.Now.Add(time.Minute)}
	j.refuses(cancelOf(p), "publication already in progress on "+below.Key())
	j, p = nativeJournal(t)
	// An optional review nobody waits for is no reason to unmake a finished one.
	j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": {Mode: "optional"}}}), Event{Pull: &p, Snapshot: true})
	j.ask(p, "rabbit")
	j.record(done(p))
	j.refuses(cancelOf(p), "no review round is open")
}

// Whoever fixes what was found does not wait for the rest. Unattended, nobody does.
func TestFixingInACancelledRound(t *testing.T) {
	j, p := nativeJournal(t)
	never := Duration(0)
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(true)}}}, set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate}, Deadline: &never}))
	j.ask(p, "rabbit")
	found := Review{Request: Request{p.Target, "codex"}, Result: "findings", Observed: j.s.Now, Findings: []Finding{{ID: "f1", Title: "Wrong", Head: p.Head}}}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{found}})
	claim := WorkEvent{Target: p.Target, Action: "claim", Host: "agent-1", Runner: "manual", Lease: Duration(ManualLease), FixBase: p.Head}
	j.refuses(Event{Work: &claim}, "wait for the active rabbit review")
	j.record(cancelOf(p))
	unattended := WorkEvent{Target: p.Target, Action: "claim", Host: "desk", Runner: "t3"}
	j.refuses(Event{Work: &unattended}, roundCancelled)
	j.record(Event{Work: &claim})
	if d, err := j.s.ManualDecision("o/r", p.PR, j.s.Now, "agent-1", j.s.Seq); err != nil || d.Action != "fix" {
		t.Fatal(d.Action, d.Reason, err)
	}
}

func TestCancellingInAComment(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Commands: new(true)}}})
	id := int64(0)
	say := func(name string) Event {
		id++
		return Event{PRCommand: &PRCommand{Target: p.Target, CommentID: id, CreatedAt: j.s.Now, Author: "alex", Name: name}}
	}
	n := len(j.s.activity)
	first := say(CommandCancel) // crq may only now see the pull request
	first.PRCommand.CreatedAt = j.s.Now.Add(-time.Minute)
	j.record(first)
	for _, s := range j.both() {
		cancelled(t, s, p)
	}
	j.refuses(say(CommandCancel), RefusedCancelled)
	j.refuses(say(CommandReReview), RefusedCancelled)
	early, soon := say(CommandReview), say(CommandReview)
	early.PRCommand.CreatedAt = first.PRCommand.CreatedAt.Add(-time.Second)
	soon.PRCommand.CreatedAt = first.PRCommand.CreatedAt.Add(20 * time.Second) // before crq read either
	j.refuses(early, RefusedCancelled)
	j.record(soon)
	for _, s := range j.both() {
		why(t, s, p.Target, s.Now, "review")
	}
	j.tells(p.Key(), n, "Review round cancelled by alex", "Review round restarted by alex", "Moved to the front by alex")
	j.record(Event{Pull: &p, Snapshot: true, Reviews: reviewed(p)})
	j.refuses(say(CommandCancel), RefusedNoRound)
	// A comment from before a push is about the commit it was written under.
	before := say(CommandCancel)
	j.at += time.Minute
	p.Head = strings.Repeat("e", 40)
	j.record(Event{Pull: &p, Snapshot: true})
	before.PRCommand.Head = p.Head
	j.refuses(before, RefusedNewerCommit)
	j.at += time.Minute
	j.record(Event{Tick: true})
	j.record(say(CommandCancel))
	// Back to the first commit, and that comment was about the one in between.
	before = say(CommandCancel)
	j.at += time.Minute
	p.Head = first.PRCommand.Head
	j.record(Event{Pull: &p, Snapshot: true})
	before.PRCommand.Head = p.Head
	j.refuses(before, RefusedNewerCommit)
	old := say(CommandCancel)
	old.At, old.Version = j.s.Now, 28
	if err := j.s.Check(old); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatal(err)
	}
}
