package v3

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// fixedPull is a pull request whose thread crq has just pushed a fix for.
type fixedPull struct {
	*journal
	p      Pull
	thread Finding
	t      *testing.T
}

func newFixedPull(t *testing.T) *fixedPull {
	j, p := nativeJournal(t)
	f := &fixedPull{j, p, Finding{ID: "thread:1", Title: "The pool is never closed", Path: "net/pool.go", Line: 40}, t}
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(true)}}})
	f.p.Checks = []Check{{Name: "test", State: "pass"}}
	f.p.Threads = map[string]bool{f.thread.ID: false}
	f.see("findings", f.thread)
	f.fix(strings.Repeat("f", 40))
	return f
}

// see is the next read of GitHub, where codex has answered for the current commit.
// Without a result it has not.
func (f *fixedPull) see(result string, found ...Finding) {
	f.t.Helper()
	at := f.s.Now.Add(time.Second)
	var all []Review
	if f.p.Head != f.s.Jobs[f.p.Key()].firstHead() && !f.p.Threads[f.thread.ID] {
		old := f.thread
		old.Title = EarlierHead + old.Title
		all = append(all, Review{Request: Request{f.p.Target, "codex"}, Unbound: true, Result: "findings", Observed: at.Add(-time.Hour), Findings: []Finding{old}})
	}
	if result != "" {
		all = append(all, Review{Request: Request{f.p.Target, "codex"}, Result: result, Observed: at, Findings: found})
	}
	p := f.p
	f.record(Event{Pull: &p, Snapshot: true, Reviews: all})
}

func (j *Job) firstHead() string {
	if j == nil || len(j.Fixes()) == 0 {
		return ""
	}
	fixes := j.Fixes()
	return fixes[len(fixes)-1].Head
}

func (f *fixedPull) fix(commit string) {
	f.t.Helper()
	clean, old := false, f.p.Target
	for _, e := range []WorkEvent{{Action: "claim", Runner: "codex"}, {Action: "start"}, {Action: "bind"}, {Action: "finished", Commit: commit, Dirty: &clean}, {Action: "begin_publish", Commit: commit}} {
		if e.Target, e.Host = old, "studio"; e.Action != "claim" {
			e.Receipt = f.s.Jobs[f.p.Key()].Work.Receipt
		}
		f.record(Event{Work: &e})
	}
	f.p.Head = commit
	f.see("")
	f.record(Event{Work: &WorkEvent{Target: old, Host: "studio", Receipt: f.s.Jobs[f.p.Key()].Work.Receipt, Action: "ack"}})
}

func (f *fixedPull) next() []string {
	f.t.Helper()
	var out []string
	for i, s := range f.both() {
		var got []string
		for _, n := range s.NextFixed(func(string) bool { return false }, s.Now) {
			got = append(got, n.Thread+" "+n.Commit[:4]+" "+n.Status)
		}
		if i > 0 && !slices.Equal(got, out) {
			f.t.Fatalf("%v, but %v after a restart", out, got)
		}
		out = got
	}
	return out
}

func (f *fixedPull) settle(status, reason string) {
	f.t.Helper()
	n := f.s.NextFixed(func(string) bool { return false }, f.s.Now)[0]
	n.Status, n.Reason = status, reason
	f.record(Event{Fixed: &n})
}

// The thread of a fix is resolved once its reviewer has looked at that fix and does
// not report it any more. Then the pull request is done, without another round.
func TestThreadsOfAFixAreResolved(t *testing.T) {
	f := newFixedPull(t)
	if got := f.next(); len(got) != 0 {
		t.Fatal("nobody has looked at the fix yet", got)
	}
	f.see("clean")
	if got := f.next(); !slices.Equal(got, []string{"thread:1 ffff "}) {
		t.Fatal(got)
	}
	if d, err := f.s.Why("o/r", 1, f.s.Now); err != nil || d.Action != "fix" || !strings.Contains(d.AutofixBlocked, "resolve its outstanding thread") {
		t.Fatal("a second fix must not begin for the same thread", d.Action, d.AutofixBlocked, err)
	}
	wrong := f.s.NextFixed(func(string) bool { return false }, f.s.Now)[0]
	wrong.Status = ThreadResolved
	f.refuses(Event{Fixed: &wrong}, "invalid result")
	f.settle(ThreadReserved, "")
	if got := f.next(); !slices.Equal(got, []string{"thread:1 ffff reserved"}) {
		t.Fatal("a lost answer is looked up again", got)
	}
	f.settle(ThreadResolved, "")
	if got := f.next(); len(got) != 0 {
		t.Fatal(got)
	}
	last := f.s.Activity()[len(f.s.Activity())-1]
	if text, level := last.Says(); text != "Resolved after its fix, Codex does not report it any more: The pool is never closed" || level != "ok" {
		t.Fatal(text, level)
	}
	f.p.Threads = map[string]bool{f.thread.ID: true}
	f.see("clean")
	for _, s := range f.both() {
		if d, err := s.Why("o/r", 1, s.Now); err != nil || d.Action != "done" || s.Jobs["o/r#1"].Rounds[f.p.Head].confirmationSeq != 0 {
			t.Fatal(d.Action, d.Reason, err)
		}
	}
	// Somebody opens it again. That is theirs.
	f.p.Threads = map[string]bool{f.thread.ID: false}
	f.see("clean")
	if got := f.next(); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestThreadsThatStayOpen(t *testing.T) {
	other := Finding{ID: "thread:2", Title: "Another one", Path: "net/dial.go", Line: 7}
	same := Finding{ID: "thread:2", Title: "The pool leaks", Path: "net/pool.go", Line: 90}
	for name, tc := range map[string]struct {
		play func(f *fixedPull)
		want int
		fix  bool // another fix may begin
	}{
		"its reviewer cannot review it": {play: func(f *fixedPull) { f.see("unavailable") }},
		"it may be the same again": {func(f *fixedPull) {
			f.p.Threads = map[string]bool{f.thread.ID: false, same.ID: false}
			f.see("findings", same)
		}, 0, true},
		"it found something else": {func(f *fixedPull) {
			f.p.Threads = map[string]bool{f.thread.ID: false, other.ID: false}
			f.see("findings", other)
		}, 0, true},
		"a finding of a review that cannot count": {func(f *fixedPull) {
			f.p.Threads = map[string]bool{f.thread.ID: false, same.ID: false}
			at := f.s.Now.Add(time.Second)
			p := f.p
			f.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{f.p.Target, "codex"}, Result: "clean", Observed: at},
				{Request: Request{f.p.Target, "codex"}, Unbound: true, Result: "findings", Observed: at, Findings: []Finding{same}}}})
		}, 0, true},
		"a person settled what it found": {func(f *fixedPull) {
			f.p.Threads = map[string]bool{f.thread.ID: false, other.ID: false}
			f.see("findings", other)
			f.p.Threads[other.ID] = true
			f.see("findings", other)
		}, 1, false},
		"it does not say where": {func(f *fixedPull) { f.see("findings", Finding{ID: "review:9", Title: "Look again", Head: f.p.Head}) }, 0, true},
		"somebody else pushed on top": {func(f *fixedPull) {
			f.p.Head = strings.Repeat("e", 40)
			f.see("clean")
		}, 0, true},
		"somebody opened it again": {play: func(f *fixedPull) {
			f.see("clean")
			f.settle(ThreadReserved, "")
			f.p.Threads = map[string]bool{f.thread.ID: true}
			f.see("clean")
			f.p.Threads = map[string]bool{f.thread.ID: false}
			f.see("clean")
			next := f.s.NextFixed(func(string) bool { return false }, f.s.Now)
			if len(next) != 1 || f.s.CanResolve(next[0], f.s.Now) == nil {
				f.t.Fatal("it would be resolved again", next)
			}
			next[0].Status, next[0].Reason, next[0].RetryAt = ThreadBlocked, "the pull request changed first", f.s.Now.Add(2*time.Second)
			f.record(Event{Fixed: &next[0]})
			f.see("clean")
		}},
		"it is not for crq": {play: func(f *fixedPull) {
			f.p.SkipReason = "skip label"
			f.see("clean")
		}},
		"it is on hold": {play: func(f *fixedPull) {
			f.see("clean")
			f.record(Event{Hold: &Hold{Target: f.p.Target, Reason: "wait"}})
		}},
		"fixes were switched off": {play: func(f *fixedPull) {
			f.see("clean")
			f.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(false)}}})
		}},
		"it is read again first": {play: func(f *fixedPull) {
			f.see("clean")
			f.record(Event{Invalidate: []Target{f.p.Target}})
		}},
		"somebody works on it": {play: func(f *fixedPull) {
			f.see("clean")
			f.record(Event{Work: &WorkEvent{Target: f.p.Target, Action: "claim", Host: "laptop", Runner: "manual"}})
		}},
		"somebody wrote in it": {play: func(f *fixedPull) {
			f.see("clean")
			f.settle(ThreadLeft, "somebody else wrote in it")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixedPull(t)
			tc.play(f)
			if got := f.next(); len(got) != tc.want {
				t.Fatal(got)
			}
			err := f.s.Check(Event{At: f.s.Now, Version: JournalVersion, Work: &WorkEvent{Target: f.p.Target, Action: "claim", Host: "studio", Runner: "codex"}})
			if (err == nil) != tc.fix {
				t.Fatalf("another fix: %v", err)
			}
		})
	}
}

// Two fixes in a row, and the reviewer is content with the second. That settles the
// thread of the first one as well.
func TestALaterFixSettlesAnEarlierThread(t *testing.T) {
	f := newFixedPull(t)
	again := Finding{ID: "thread:2", Title: "The pool leaks", Path: "net/pool.go", Line: 90}
	f.p.Threads = map[string]bool{f.thread.ID: false, again.ID: false}
	f.see("findings", again)
	f.fix(strings.Repeat("d", 40))
	if got := f.s.Jobs["o/r#1"].Fixes(); len(got[0].Threads) != 1 || got[0].Threads[again.ID] != "codex" {
		t.Fatal("the codex runner does not get a thread on an earlier commit", got[0])
	}
	f.see("clean")
	if got := f.next(); !slices.Equal(got, []string{"thread:2 dddd ", "thread:1 ffff "}) {
		t.Fatal(got)
	}
}

// cubic reviews by itself here, and no rule names it.
func TestTheThreadOfAReviewerWithoutARule(t *testing.T) {
	f := newFixedPull(t)
	theirs := Finding{ID: "thread:9", Title: "A leak", Path: "db/rows.go", Line: 3}
	look := func(result string, found ...Finding) {
		t.Helper()
		at := f.s.Now.Add(time.Second)
		reviews := []Review{{Request: Request{f.p.Target, "codex"}, Result: "clean", Observed: at}}
		if result != "" {
			reviews = append(reviews, Review{Request: Request{f.p.Target, "cubic"}, Result: result, Observed: at, Findings: found})
		}
		if len(found) == 0 {
			old := theirs
			old.Title = EarlierHead + old.Title
			reviews = append(reviews, Review{Request: Request{f.p.Target, "cubic"}, Unbound: true, Result: "findings", Observed: at.Add(-time.Hour), Findings: []Finding{old}})
		}
		p := f.p
		f.record(Event{Pull: &p, Snapshot: true, Reviews: reviews})
	}
	f.p.Threads = map[string]bool{f.thread.ID: true, theirs.ID: false}
	look("findings", theirs)
	f.fix(strings.Repeat("d", 40))
	for _, result := range []string{"", "running", "unavailable"} {
		look(result)
		if got := f.next(); len(got) != 0 {
			t.Fatalf("cubic answered %q, and %v", result, got)
		}
	}
	look("clean")
	if got := f.next(); !slices.Equal(got, []string{"thread:9 dddd "}) {
		t.Fatal(got)
	}
}

// A reservation is settled as it was made, also after another fix. Only then does
// that fix get one of its own.
func TestAReservationOutlivesItsCommit(t *testing.T) {
	f := newFixedPull(t)
	f.see("clean")
	f.settle(ThreadReserved, "")
	again := Finding{ID: "thread:2", Title: "The pool leaks", Path: "net/pool.go", Line: 90}
	f.p.Threads = map[string]bool{f.thread.ID: false, again.ID: false}
	f.see("findings", again)
	f.fix(strings.Repeat("d", 40))
	f.see("clean")
	if got := f.next(); !slices.Equal(got, []string{"thread:1 ffff reserved", "thread:2 dddd "}) {
		t.Fatal(got)
	}
	next := f.s.NextFixed(func(string) bool { return false }, f.s.Now)
	if err := f.s.CanResolve(next[0], f.s.Now); err == nil {
		t.Fatal("wrote for a commit that is not the current one")
	}
	fresh := next[0]
	fresh.Target = f.p.Target
	f.refuses(Event{Fixed: &fresh}, "not one that crq may resolve now")
	settled := next[0]
	settled.Status, settled.Reason, settled.RetryAt = ThreadBlocked, "the pull request changed first", f.s.Now.Add(2*time.Second)
	f.record(Event{Fixed: &settled})
	f.see("clean")
	f.see("clean", []Finding{}...)
	if got := f.next(); !slices.Equal(got, []string{"thread:2 dddd ", "thread:1 ffff "}) {
		t.Fatal(got)
	}
}

// The codex runner leaves out a thread on an earlier commit. Whether its reviewer
// looks again says nothing about the fix.
func TestAThreadLeftOutDoesNotStopTheNextFix(t *testing.T) {
	f := newFixedPull(t)
	theirs := Finding{ID: "thread:9", Title: EarlierHead + "A leak", Path: "db/rows.go", Line: 3}
	look := func(found Finding) {
		t.Helper()
		at := f.s.Now.Add(time.Second)
		f.p.Threads = map[string]bool{f.thread.ID: true, "thread:2": true, theirs.ID: false}
		f.p.Threads[found.ID] = false
		p := f.p
		f.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{
			{Request: Request{f.p.Target, "codex"}, Result: "findings", Observed: at, Findings: []Finding{found}},
			{Request: Request{f.p.Target, "cubic"}, Unbound: true, Result: "findings", Observed: at.Add(-time.Hour), Findings: []Finding{theirs}}}})
	}
	look(Finding{ID: "thread:2", Title: "The pool leaks", Path: "net/pool.go", Line: 90})
	f.fix(strings.Repeat("d", 40))
	look(Finding{ID: "thread:3", Title: "The pool still leaks", Path: "net/pool.go", Line: 91})
	claim := WorkEvent{Target: f.p.Target, Action: "claim", Host: "studio", Runner: "codex"}
	if err := f.s.Check(Event{At: f.s.Now, Version: JournalVersion, Work: &claim}); err != nil {
		t.Fatal(err)
	}
}

// Somebody settled another finding without a change, and the look that this asks for
// had to wait for the thread.
func TestAnOwedLookIsNotForgotten(t *testing.T) {
	f := newFixedPull(t)
	other := Finding{ID: "thread:2", Title: "Another one", Path: "net/dial.go", Line: 7}
	f.p.Threads = map[string]bool{f.thread.ID: false, other.ID: false}
	f.see("findings", other)
	f.p.Threads[other.ID] = true
	f.see("findings", other)
	if r := f.s.Jobs["o/r#1"].Rounds[f.p.Head]; r.confirmationSeq != 0 || !r.confirmPending {
		t.Fatal("the look must wait for the other thread")
	}
	f.settle(ThreadReserved, "")
	f.settle(ThreadResolved, "")
	f.p.Threads = map[string]bool{f.thread.ID: true, other.ID: true}
	f.see("findings", other)
	for _, s := range f.both() {
		if s.Jobs["o/r#1"].Rounds[f.p.Head].confirmationSeq == 0 {
			t.Fatal("nobody looks again, although a finding was settled without a change")
		}
	}
}
