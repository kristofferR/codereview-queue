package v3

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// takesCommands is a journal that owns its settings and allows /crq on o/r.
func takesCommands(t *testing.T, m Import) *journal {
	t.Helper()
	j := &journal{t: t, s: New()}
	j.record(Event{Policy: &m.Policy}, Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Commands: new(true)}}})
	return j
}

// Two required co-reviewers that both approved the current commit.
func answeredPR(t *testing.T) (*journal, Pull, []Review) {
	t.Helper()
	m, p := accountFixture(gate, gate)
	j := takesCommands(t, m)
	reviews := []Review{
		{Request: Request{p.Target, "codex"}, Result: "clean", Observed: base.Add(time.Second)},
		{Request: Request{p.Target, "greptile"}, Result: "clean", Observed: base.Add(time.Second)},
	}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: reviews})
	why(t, j.s, p.Target, j.s.Now, "done")
	return j, p, reviews
}

func command(j *journal, p Pull, id int64, name string) *PRCommand {
	return &PRCommand{Target: p.Target, CommentID: id, CreatedAt: j.s.Now, Author: "octocat", Name: name}
}

// refusedAs checks both the reason and that the journal will not accept the
// command as if it had run.
func refusedAs(t *testing.T, s *State, c *PRCommand, want string) {
	t.Helper()
	got, err := s.PRCommandRefusal(*c, s.Now)
	if err != nil || got != want {
		t.Fatalf("%s %s: refused %q (%v), want %q", c.Name, c.Reviewer, got, err, want)
	}
	if want != "" && s.Check(Event{At: s.Now, Version: JournalVersion, PRCommand: c}) == nil {
		t.Fatalf("journal accepted a command refused as %s", want)
	}
}

func TestPRCommandUsesUpItsComment(t *testing.T) {
	j, p, _ := answeredPR(t)
	stop := command(j, p, 41, CommandStop)
	unknown := command(j, p, 42, "")
	unknown.Refused = RefusedUnknownCommand
	j.record(Event{PRCommand: stop}, Event{PRCommand: unknown})
	for _, s := range append(j.both(), restored(t, j.s)) {
		d := why(t, s, p.Target, s.Now, "blocked")
		if d.Hold != "stopped by octocat in https://github.com/o/r/pull/1#issuecomment-41" {
			t.Fatalf("hold = %q", d.Hold)
		}
		resume := command(&journal{s: s}, p, 41, CommandResume)
		for _, id := range []int64{41, 42} {
			resume.CommentID = id
			if !s.PRCommandHandled(id) || s.Check(Event{At: s.Now, Version: JournalVersion, PRCommand: resume}) == nil {
				t.Fatalf("comment %d can run again", id)
			}
		}
		resume.CommentID = 43
		if err := s.Check(Event{At: s.Now, Version: JournalVersion, PRCommand: resume}); err != nil {
			t.Fatal(err)
		}
		for name, change := range map[string]func(*Event){
			"an old journal":   func(e *Event) { e.Version = 20 },
			"an old comment":   func(e *Event) { e.PRCommand.CreatedAt = s.Now.Add(-PRCommandWindow) },
			"another head":     func(e *Event) { e.PRCommand.Head = strings.Repeat("c", 40) },
			"no author":        func(e *Event) { e.PRCommand.Author = "" },
			"a made-up name":   func(e *Event) { e.PRCommand.Name = "merge" },
			"a made-up reason": func(e *Event) { e.PRCommand.Refused = "please" },
			"typed text":       func(e *Event) { e.PRCommand.Name, e.PRCommand.Reviewer = CommandReReview, "$(id)" },
		} {
			c := *resume
			e := Event{At: s.Now, Version: JournalVersion, PRCommand: &c}
			change(&e)
			if s.Check(e) == nil {
				t.Errorf("accepted %s", name)
			}
		}
	}
	// The journal, not a flag on some host, says where commands are allowed.
	j.record(Event{Repo: &RepoRecord{Repo: "o/r"}})
	j.refuses(Event{PRCommand: command(j, p, 43, CommandResume)}, "does not take")
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Commands: new(true)}}})
	if gone, err := j.s.Try(Event{Repo: &RepoRecord{Repo: "o/r", Removed: true, Reason: "gone", Options: Options{Commands: new(true)}}}); err != nil || gone.TakesCommands("o/r") {
		t.Fatal("a removed repository takes commands", err)
	}

	// A comment is only forgotten once it is too old to run at all.
	j.at = PRCommandWindow
	j.record(Event{Tick: true})
	j.record(Event{PRCommand: command(j, p, 44, CommandResume)})
	if j.s.PRCommandHandled(41) || !j.s.PRCommandHandled(44) {
		t.Fatal("used comments are not bounded by the window")
	}
	checkTrace(t, j.log.Bytes(), 0, int(j.s.Seq))
}

func TestResumeOnlyLiftsAHoldItCouldSee(t *testing.T) {
	j, p, _ := answeredPR(t)
	early := command(j, p, 41, CommandResume)
	refusedAs(t, j.s, early, RefusedNotHeld)
	j.record(Event{Hold: &Hold{Target: p.Target, Reason: "waiting for a release"}})
	refusedAs(t, j.s, early, RefusedNewerHold)
	refusedAs(t, j.s, command(j, p, 42, CommandStop), RefusedHeld)
	refusedAs(t, j.s, command(j, p, 42, CommandReview), RefusedHeld)
	j.record(Event{PRCommand: command(j, p, 43, CommandResume)})

	// Both comments can be waiting when the writer first looks. The hold
	// dates from the stop comment, not from when the writer got to it.
	stop := command(j, p, 44, CommandStop)
	resume := command(j, p, 45, CommandResume)
	j.record(Event{Tick: true}, Event{PRCommand: stop})
	refusedAs(t, j.s, resume, "")
	j.record(Event{PRCommand: resume})
	checkTrace(t, j.log.Bytes(), 0, int(j.s.Seq))
	for _, s := range j.both() {
		why(t, s, p.Target, s.Now, "done")
	}
	j.s.Jobs[p.Key()].Hold = ImportedCommandHold
	refusedAs(t, j.s, command(j, p, 46, CommandResume), RefusedOperatorHold)
}

func TestReReviewIsOneFreshPass(t *testing.T) {
	for _, only := range []string{"codex", ""} {
		j, p, reviews := answeredPR(t)
		again := command(j, p, 41, CommandReReview)
		again.Reviewer = only
		j.record(Event{PRCommand: again})
		asked := j.s.Now
		// The approvals from before the command are still on GitHub.
		j.record(Event{Pull: &p, Snapshot: true, Reviews: reviews})
		for _, s := range j.both() {
			d := why(t, s, p.Target, s.Now, "review")
			codex, greptile := s.NextCommand("codex", s.Now), s.NextCommand("greptile", s.Now)
			if codex == nil || !codex.ConfirmationAfter.Equal(asked) || reviewer(d, "codex").AnsweredHead != "" {
				t.Fatalf("only=%q: codex not asked again: %+v", only, codex)
			}
			if kept := reviewer(d, "greptile").AnsweredHead == p.Head; kept != (only == "codex") || kept != (greptile == nil) {
				t.Fatalf("only=%q: greptile answer kept=%t, asked again=%t", only, kept, greptile != nil)
			}
		}
		for _, r := range reviews {
			r.Observed = j.s.Now
			reviews = append(reviews, r)
		}
		j.record(Event{Pull: &p, Snapshot: true, Reviews: reviews})
		for _, s := range j.both() {
			why(t, s, p.Target, s.Now, "done")
			refusedAs(t, s, command(&journal{s: s}, p, 42, CommandReReview), RefusedConfirmed)
		}
	}
}

func TestPRCommandsStayInsideTheRules(t *testing.T) {
	ask := func(name, reviewer string, setup func(*Import, *Pull) []Review) (*State, *PRCommand) {
		t.Helper()
		m, p := accountFixture(gate, gate)
		reviews := setup(&m, &p)
		j := takesCommands(t, m)
		j.record(Event{Pull: &p, Snapshot: true, Reviews: reviews})
		c := command(j, p, 41, name)
		c.Reviewer = reviewer
		return j.s, c
	}
	answer := func(p *Pull, name string) Review {
		return Review{Request: Request{p.Target, name}, Result: "clean", Observed: base.Add(time.Second)}
	}
	automatic := func(m *Import, p *Pull) []Review {
		codex := m.Policy.Reviewers["codex"]
		codex.Command = ""
		m.Policy.Reviewers["codex"] = codex
		return []Review{answer(p, "codex"), answer(p, "greptile")}
	}
	for _, tc := range []struct {
		name, reviewer, want string
		setup                func(*Import, *Pull) []Review
	}{
		{CommandReview, "", "", func(*Import, *Pull) []Review { return nil }},
		{CommandReview, "", RefusedNothingOwed, func(_ *Import, p *Pull) []Review { return []Review{answer(p, "codex"), answer(p, "greptile")} }},
		{CommandReview, "", RefusedExcluded, func(_ *Import, p *Pull) []Review { p.Draft = true; return nil }},
		{CommandReview, "", RefusedBehind, func(_ *Import, p *Pull) []Review { p.Behind, p.Merge = true, "fix"; return nil }},
		{CommandReReview, "", RefusedNoAnswer, func(*Import, *Pull) []Review { return nil }},
		{CommandReReview, "greptile", RefusedNoAnswer, func(_ *Import, p *Pull) []Review { return []Review{answer(p, "codex")} }},
		{CommandReReview, "bot", RefusedUnknownReviewer, func(_ *Import, p *Pull) []Review { return []Review{answer(p, "codex")} }},
		{CommandReReview, "", RefusedFindings, func(_ *Import, p *Pull) []Review {
			r := answer(p, "codex")
			r.Result, r.Findings = "findings", []Finding{{ID: "f", Title: "bug", Head: p.Head}}
			return []Review{r}
		}},
		{CommandReReview, "", RefusedOnePass, func(m *Import, p *Pull) []Review {
			once := true
			m.Policy.Rules[0].OnePass = &once
			return []Review{answer(p, "codex")}
		}},
		{CommandReReview, "codex", RefusedCannotAsk, automatic},
		{CommandReReview, "", RefusedCannotAsk, automatic},
		{CommandReReview, "greptile", "", automatic},
	} {
		s, c := ask(tc.name, tc.reviewer, tc.setup)
		refusedAs(t, s, c, tc.want)
	}

	// Skipping it at the deadline does not make a required reviewer askable.
	skipped, c := ask(CommandReReview, "", func(m *Import, p *Pull) []Review {
		window := Duration(time.Minute)
		m.Policy.Rules[0].Deadline, m.Policy.Rules[0].OnTimeout = &window, TimeoutSkip
		return automatic(m, p)[1:]
	})
	apply(t, skipped, Event{At: skipped.Now.Add(2 * time.Minute), Version: JournalVersion, Tick: true})
	if r := reviewer(why(t, skipped, c.Target, skipped.Now, "done"), "codex"); r.Status != "skipped" || r.Mode != "optional" {
		t.Fatalf("codex = %+v", r)
	}
	refusedAs(t, skipped, c, RefusedCannotAsk)

	// `review` moves the pull request up. It cannot reopen a spent budget.
	broke := func(m *Import, _ *Pull) []Review {
		cost, none := int64(5), int64(4)
		for _, name := range []string{"codex", "greptile"} {
			r := m.Policy.Reviewers[name]
			r.EstimateCents = &cost
			m.Policy.Reviewers[name] = r
		}
		m.Policy.Rules[0].BudgetCents = &none
		return nil
	}
	s, c := ask(CommandReview, "", broke)
	apply(t, s, Event{Version: JournalVersion, PRCommand: c})
	d := why(t, s, c.Target, s.Now, "blocked")
	if d.Priority != s.Seq || s.NextCommand("codex", s.Now) != nil || reviewer(d, "codex").Status != "budget" {
		t.Fatalf("priority or budget wrong after review: %+v", d)
	}

	// An unverified head answers nothing yet, but a stop never waits for it.
	apply(t, s, Event{Version: JournalVersion, Invalidate: []Target{c.Target}})
	c.CommentID = 42
	if _, err := s.PRCommandRefusal(*c, s.Now); err == nil {
		t.Fatal("decided on an unverified head")
	}
	c.Name = CommandStop
	refusedAs(t, s, c, "")
}

func TestNamedReReviewLeavesTheOthersAlone(t *testing.T) {
	window := Duration(time.Minute)
	setup := func(greptile Selection, late time.Duration) (*journal, Pull) {
		m, p := accountFixture(gate, greptile)
		m.Policy.Rules[0].Deadline = &window
		j := takesCommands(t, m)
		j.record(Event{Pull: &p, Snapshot: true})
		j.at = late
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{
			{Request: Request{p.Target, "codex"}, Result: "clean", Observed: base.Add(10 * time.Second)},
			{Request: Request{p.Target, "greptile"}, Result: "clean", Observed: base.Add(late)},
		}})
		return j, p
	}

	// A mandatory answer that came too late does not count because someone
	// else was asked again.
	j, p := setup(gate, 5*time.Minute)
	why(t, j.s, p.Target, j.s.Now, "blocked")
	again := command(j, p, 41, CommandReReview)
	again.Reviewer = "codex"
	j.record(Event{PRCommand: again})
	for _, s := range j.both() {
		d := why(t, s, p.Target, s.Now, "review") // codex still owes an answer
		if r := reviewer(d, "greptile"); r.Status != "timed_out" {
			t.Fatalf("greptile = %+v", r)
		}
		if r := reviewer(d, "codex"); r.Status != "ready" || !r.Due(d.Deadline).Equal(s.Now.Add(time.Minute)) {
			t.Fatalf("codex = %+v", r)
		}
	}

	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{
		{Request: Request{p.Target, "codex"}, Result: "clean", Observed: j.s.Now.Add(time.Second)},
		{Request: Request{p.Target, "greptile"}, Result: "clean", Observed: base.Add(5 * time.Minute)},
	}})
	for _, s := range j.both() {
		why(t, s, p.Target, s.Now, "blocked")
	}

	// An optional reviewer is asked although no required answer is missing,
	// and the gate does not wait for it.
	j, p = setup(Selection{Mode: "optional"}, 10*time.Second)
	again = command(j, p, 41, CommandReReview)
	again.Reviewer = "greptile"
	j.record(Event{PRCommand: again})
	for _, s := range j.both() {
		why(t, s, p.Target, s.Now, "done")
		if s.NextCommand("greptile", s.Now) == nil || s.NextCommand("codex", s.Now) != nil {
			t.Fatal("the named reviewer alone should be asked")
		}
	}
	j.record(Event{Hold: &Hold{Target: p.Target, Reason: "wait"}})
	if j.s.Next("greptile", j.s.Now) != nil || j.s.NextCommand("greptile", j.s.Now) != nil {
		t.Fatal("asked by name past a hold")
	}
	j.record(Event{Hold: &Hold{Target: p.Target, Release: true}})
	greptile := Request{p.Target, "greptile"}
	j.record(Event{Reserve: &greptile})
	j.record(Event{Delivery: &Delivery{Handoff: j.s.Seq, Status: "posted", CommentID: 9, CreatedAt: j.s.Now.Add(time.Second), Actor: "operator"}})
	if j.s.NextCommand("greptile", j.s.Now) != nil {
		t.Fatal("asked twice for one command")
	}
}

func TestNamedReReviewReachesALocalReviewer(t *testing.T) {
	// With nothing else pending the pull request is done, and with cubic
	// still to come its own head start must not begin again.
	for _, cubic := range []string{"off", "required"} {
		m, p := accountFixture(gate, Selection{Mode: "optional"})
		m.Policy.Reviewers["greptile"] = Reviewer{Model: "gpt"}
		m.Policy.Reviewers["cubic"] = Reviewer{Login: "cubic[bot]", Command: "@cubic review", SelfStart: Duration(time.Minute)}
		m.Policy.Rules[0].Reviewers["cubic"] = Selection{Mode: cubic}
		j := takesCommands(t, m)
		p.BaseHead = strings.Repeat("d", 40)
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: base.Add(time.Second)}}})
		if cubic == "off" {
			// An optional review is only offered along with a required one.
			j.s.Jobs[p.Key()].Rounds[p.Head].attempts["greptile"] = attempt{current: verdict{result: "clean", observed: j.s.Now, answered: j.s.Now}}
		} else {
			local := Request{p.Target, "greptile"}
			j.record(Event{Request: &local, RequestID: "first", ReviewBase: p.BaseHead})
			j.record(Event{Review: &Review{Request: local, Handoff: j.s.Seq, Result: "clean"}})
		}
		d, _ := j.s.Why(p.Repo, p.PR, j.s.Now)
		due := reviewer(d, "cubic").RetryAfter
		if j.s.Next("greptile", j.s.Now) != nil {
			t.Fatal("offered an answered review")
		}
		again := command(j, p, 41, CommandReReview)
		again.Reviewer = "greptile"
		j.record(Event{PRCommand: again})
		d, _ = j.s.Why(p.Repo, p.PR, j.s.Now)
		if j.s.Next("greptile", j.s.Now) == nil {
			t.Fatalf("cubic %s: the named local reviewer was not offered while %s", cubic, d.Action)
		}
		if got := reviewer(d, "cubic").RetryAfter; !got.Equal(due) || got.IsZero() == (cubic == "required") {
			t.Fatalf("cubic %s: its start moved from %v to %v", cubic, due, got)
		}
	}
}

// staged runs codex, and cubic if it is wanted, before greptile. Every window
// is 30 minutes and all times are minutes into the round.
type staged struct {
	*journal
	p       Pull
	reviews []Review
	ids     int64
}

func newStaged(t *testing.T, first ...string) *staged {
	m, p := accountFixture(gate, Selection{Mode: "required", MustAnswer: true, Stage: 1})
	m.Policy.Reviewers["cubic"] = Reviewer{Login: "cubic[bot]", Command: "@cubic review"}
	for _, name := range first {
		m.Policy.Rules[0].Reviewers[name] = gate
	}
	window := Duration(30 * time.Minute)
	m.Policy.Rules[0].Deadline, m.Policy.Rules[0].OnTimeout = &window, TimeoutHalt
	m.Policy.Rules = append(m.Policy.Rules, Rule{ID: "codex", Scope: Scope{Repo: "o/r"}, Deadline: &window, DeadlineFor: "codex", OnTimeout: TimeoutSkip})
	v := &staged{journal: takesCommands(t, m), p: p}
	v.record(Event{Pull: &p, Snapshot: true})
	return v
}

func (v *staged) see(minute int, name, result string) {
	v.t.Helper()
	v.at = time.Duration(minute) * time.Minute
	v.reviews = append(v.reviews, Review{Request: Request{v.p.Target, name}, Result: result, Observed: base.Add(v.at)})
	v.record(Event{Pull: &v.p, Snapshot: true, Reviews: slices.Clone(v.reviews)})
}

func (v *staged) ask(minute int, name string) {
	v.t.Helper()
	v.at = time.Duration(minute) * time.Minute
	v.ids++
	v.record(Event{Reserve: &Request{v.p.Target, name}})
	v.record(Event{Delivery: &Delivery{Handoff: v.s.Seq, Status: "posted", CommentID: v.ids, CreatedAt: v.s.Now, Actor: "operator"}})
}

func (v *staged) again(minute int) {
	v.t.Helper()
	v.at = time.Duration(minute) * time.Minute
	c := command(v.journal, v.p, 41, CommandReReview)
	c.Reviewer, c.CreatedAt = "codex", base.Add(v.at)
	v.record(Event{PRCommand: c})
}

// until lets time pass without a record.
func (v *staged) until(minute int, want string) {
	v.t.Helper()
	d, _ := v.s.Why(v.p.Repo, v.p.PR, base.Add(time.Duration(minute)*time.Minute))
	if r := reviewer(d, "greptile"); r.Status != want {
		v.t.Fatalf("minute %d: greptile is %s, want %s (deadline %v)", minute, r.Status, want, r.Deadline)
	}
}

func (v *staged) greptile(want string) {
	v.t.Helper()
	for _, s := range append(v.both(), restored(v.t, v.s)) {
		d, err := s.Why(v.p.Repo, v.p.PR, s.Now)
		if r := reviewer(d, "greptile"); err != nil || r.Status != want {
			v.t.Fatalf("minute %d: greptile is %s, want %s (deadline %v, %v)", v.at/time.Minute, r.Status, want, r.Deadline, err)
		}
	}
}

// A later stage's window opens when the earlier one is done. Asking that
// earlier reviewer again must neither cut short nor extend a window that was
// already open, and must not open one early.
func TestNamedReReviewKeepsLaterStageClocks(t *testing.T) {
	for name, run := range map[string]func(*staged){
		"a valid answer stays valid": func(v *staged) {
			v.see(20, "codex", "clean")
			v.ask(25, "greptile")
			v.see(35, "greptile", "clean") // over 30 minutes into the round, 15 into its own window
			v.again(40)
			v.greptile("clean")
			v.ask(45, "codex")
			v.see(60, "codex", "clean")
			v.greptile("clean")
		},
		"a running review keeps its deadline": func(v *staged) {
			v.see(20, "codex", "clean")
			v.ask(25, "greptile")
			v.again(40)
			v.greptile("requested")
			v.ask(45, "codex")
			v.see(60, "codex", "clean")
			v.greptile("timed_out") // at 50, whatever codex did
		},
		"a late answer stays late after a skip": func(v *staged) {
			v.see(40, "codex", "clean") // skipped at 30, which opened the next stage
			v.ask(45, "greptile")
			v.see(65, "greptile", "clean")
			v.greptile("timed_out")
			v.again(66)
			v.greptile("timed_out")
			v.ask(67, "codex")
			v.see(70, "codex", "clean")
			v.greptile("timed_out")
		},
		"a late answer nobody asked for stays late": func(v *staged) {
			v.see(20, "codex", "clean")
			v.see(55, "greptile", "clean")
			v.greptile("timed_out")
			v.again(60)
			v.greptile("timed_out")
			v.ask(61, "codex")
			v.see(70, "codex", "clean")
			v.greptile("timed_out")
		},
		"a reviewer that had not begun gets a whole window": func(v *staged) {
			v.see(20, "codex", "clean")
			v.again(40)
			v.greptile("waiting")
			v.ask(45, "codex")
			v.see(60, "codex", "clean")
			v.greptile("ready")
		},
	} {
		t.Run(name, func(t *testing.T) {
			v := newStaged(t)
			run(v)
			checkTrace(t, v.log.Bytes(), 0, int(v.s.Seq))
		})
	}

	// Greptile starts by itself while cubic still holds its stage closed.
	v := newStaged(t, "cubic")
	v.see(20, "codex", "clean")
	v.see(21, "greptile", "running")
	v.again(22)
	v.ask(23, "codex")
	v.see(27, "cubic", "clean")
	v.see(29, "codex", "clean") // opens the stage, so greptile has until 59
	v.see(55, "greptile", "clean")
	v.greptile("clean")
	checkTrace(t, v.log.Bytes(), 0, int(v.s.Seq))
}

// An earlier reviewer can lose its answer without anyone asking, when its
// check runs again on the same commit. The stage it opened stays open since
// then, until the later reviewer itself starts over.
func TestStageStaysOpenWhenAnEarlierReviewerRunsAgain(t *testing.T) {
	for _, action := range []TimeoutAction{TimeoutHalt, TimeoutSkip} {
		ended := map[TimeoutAction]string{TimeoutHalt: "timed_out", TimeoutSkip: "skipped"}[action]
		start := func() *staged {
			v := newStaged(t, "cubic")
			window := Duration(30 * time.Minute)
			v.record(set(Rule{ID: "greptile", Scope: Scope{Repo: "o/r"}, Deadline: &window, DeadlineFor: "greptile", OnTimeout: action}))
			v.see(11, "codex", "clean")
			v.see(15, "cubic", "clean") // opens greptile's stage until 45
			v.ask(25, "greptile")
			return v
		}
		for _, again := range []string{"cubic", "codex"} { // codex would be skipped at 30, which is later than its answer
			v := start()
			v.see(43, again, "running")
			v.greptile("requested")
			v.until(44, "requested")
			v.until(46, ended)
			v.see(50, again, "clean")
			v.greptile(ended)
			checkTrace(t, v.log.Bytes(), 0, int(v.s.Seq))
		}

		// A rule that no longer requires cubic does not move the window either.
		v := start()
		v.at = 40 * time.Minute
		v.record(set(Rule{ID: "optional", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": {Mode: "optional"}}}))
		v.until(44, "requested")
		v.until(46, ended)

		// Its own re-review, a confirmation and a new commit all start over.
		v = start()
		v.see(30, "greptile", "clean")
		c := command(v.journal, v.p, 41, CommandReReview)
		c.Reviewer = "greptile"
		v.at = 50 * time.Minute
		c.CreatedAt = base.Add(v.at)
		v.record(Event{PRCommand: c})
		v.until(79, "ready")
		v.until(81, ended)
		v.see(55, "cubic", "running") // before greptile could be asked
		v.until(81, "waiting")

		v = start()
		v.see(30, "greptile", "clean")
		v.at = 50 * time.Minute
		all := command(v.journal, v.p, 41, CommandReReview)
		all.CreatedAt = base.Add(v.at)
		v.record(Event{PRCommand: all})
		v.reviews = nil
		v.see(60, "codex", "clean")
		v.see(65, "cubic", "clean")
		v.until(94, "ready")
		v.until(96, ended)

		v.p.Head = strings.Repeat("e", 40)
		v.reviews = nil
		v.see(100, "codex", "clean")
		v.see(105, "cubic", "clean")
		v.until(134, "ready")
		v.until(136, ended)
	}
}

func TestCommandsAroundAnAutomaticMerge(t *testing.T) {
	j, p := mergeJournal(t)
	done := reviewed(p, Review{Request: Request{p.Target, "rabbit"}, Result: "clean", Observed: base.Add(5 * time.Second)})
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Merge: new("squash"), Commands: new(true)}}}, Event{Pull: &p, Snapshot: true, Reviews: done})
	if j.s.NextMerge(anyPull, j.s.Now) == nil {
		t.Fatal("not ready to merge")
	}
	// Rabbit is optional and the pull request stays done, but someone just
	// asked for its opinion again.
	again := command(j, p, 41, CommandReReview)
	again.Reviewer = "rabbit"
	j.record(Event{PRCommand: again})
	for _, s := range append(j.both(), restored(t, j.s)) {
		why(t, s, p.Target, s.Now, "done")
		until, err := s.CheckMerge(mergeOf(p), s.Now)
		if err == nil || err.Error() != "waiting for rabbit to finish" || !until.Equal(s.Now.Add(mergePatience)) {
			t.Fatalf("merge until %v: %v", until, err)
		}
		if _, err := s.CheckMerge(mergeOf(p), until); err != nil {
			t.Fatalf("still waiting after %s: %v", mergePatience, err)
		}
	}
	j.at = mergePatience
	m := mergeOf(p)
	j.record(Event{Merge: &m})
	for i, name := range []string{CommandStop, CommandReview, CommandReReview} {
		refusedAs(t, j.s, command(j, p, int64(50+i), name), RefusedMerging)
	}
	refusedAs(t, j.s, command(j, p, 60, CommandExplain), "")
	checkTrace(t, j.log.Bytes(), 0, int(j.s.Seq))
}

func TestNamedReReviewRestartsOnlyItsOwnSkipWindow(t *testing.T) {
	v := newStaged(t, "cubic")
	window := Duration(30 * time.Minute)
	v.record(set(Rule{ID: "cubic", Scope: Scope{Repo: "o/r"}, Deadline: &window, DeadlineFor: "cubic", OnTimeout: TimeoutSkip}))
	v.see(10, "codex", "clean")
	v.again(20)
	for _, s := range append(v.both(), restored(t, v.s)) {
		for _, tc := range []struct {
			minute       int
			codex, cubic string
		}{{29, "ready", "ready"}, {31, "ready", "skipped"}, {49, "ready", "skipped"}, {51, "skipped", "skipped"}} {
			d, err := s.Why(v.p.Repo, v.p.PR, base.Add(time.Duration(tc.minute)*time.Minute))
			if codex, cubic := reviewer(d, "codex").Status, reviewer(d, "cubic").Status; err != nil || codex != tc.codex || cubic != tc.cubic {
				t.Fatalf("minute %d: codex %s, cubic %s, want %+v (%v)", tc.minute, codex, cubic, tc, err)
			}
		}
	}
}
