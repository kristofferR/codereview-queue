package v3

import (
	"testing"
	"time"
)

func TestNextRead(t *testing.T) {
	const s, m = time.Second, time.Minute
	see := func(p Pull, codex string) Event {
		e := Event{Pull: &p, Snapshot: true}
		if codex != "" {
			e.Reviews = []Review{{Request: Request{p.Target, "codex"}, Result: codex, Observed: base.Add(5 * s)}}
		}
		return e
	}
	merge := func(p Pull, state string) Pull { p.Merge, p.Reason = state, "GitHub says so"; return p }
	for name, tc := range map[string]struct {
		play  func(*journal, Pull)
		after map[time.Duration]time.Duration // since that: how long the read is good for
	}{
		"nothing is expected": {func(j *journal, p Pull) { j.record(see(p, "clean")) }, map[time.Duration]time.Duration{0: 20 * m, time.Hour: 20 * m}},
		"GitHub works out the merge": {func(j *journal, p Pull) { j.record(see(merge(p, "wait"), "clean")) },
			map[time.Duration]time.Duration{0: 15 * s, 40 * s: 20 * s, 5 * m: 30 * s, 30 * m: 90 * s, 24 * time.Hour: 20 * m}},
		"since when is not in an older journal": {func(j *journal, p Pull) {
			j.record(see(merge(p, "wait"), "clean"))
			j.s.Jobs["o/r#1"].gateSince = time.Time{}
		}, map[time.Duration]time.Duration{0: 15 * s, 5 * m: 30 * s}},
		"checks are running": {func(j *journal, p Pull) {
			p = merge(p, "wait")
			p.Checks = []Check{{Name: "test", State: "pending"}}
			j.record(see(p, "clean"))
		}, map[time.Duration]time.Duration{0: 15 * s, 5 * m: 30 * s}},
		"checks and a review": {func(j *journal, p Pull) { j.record(see(merge(p, "wait"), "running")) }, map[time.Duration]time.Duration{0: 15 * s, 5 * m: m}},
		"a review was asked for": {func(j *journal, p Pull) {
			j.record(Event{Reserve: &Request{p.Target, "codex"}})
			j.record(Event{Delivery: &Delivery{Status: "posted", Handoff: j.s.Seq, CommentID: 7, CreatedAt: j.s.Now, Actor: "operator"}})
		}, map[time.Duration]time.Duration{0: 15 * s, 5 * m: 30 * s}},
		"protection blocks it": {func(j *journal, p Pull) { j.record(see(merge(p, "blocked"), "clean")) },
			map[time.Duration]time.Duration{0: 15 * s, 2 * m: m, 2 * time.Hour: 20 * m}},
		"a conversation is open": {func(j *journal, p Pull) {
			p.Threads = map[string]bool{"thread:one": false, "thread:two": true}
			j.record(see(p, "clean"))
		}, map[time.Duration]time.Duration{0: 5 * m, time.Hour: 5 * m}},
		"a draft": {func(j *journal, p Pull) {
			p.Draft = true
			j.record(see(merge(p, "blocked"), ""))
		}, map[time.Duration]time.Duration{0: 20 * m}},
		"the read failed": {func(j *journal, p Pull) { j.record(Event{Invalidate: []Target{p.Target}}) }, map[time.Duration]time.Duration{0: m}},
		"nobody read it":  {func(j *journal, _ Pull) { delete(j.s.Jobs, "o/r#1") }, map[time.Duration]time.Duration{0: m}},
		"nobody comes back": {func(j *journal, p Pull) {
			p.Closed = true
			j.record(see(p, ""))
		}, map[time.Duration]time.Duration{0: -1}},
	} {
		t.Run(name, func(t *testing.T) {
			j, p := nativeJournal(t)
			tc.play(j, p)
			for age, want := range tc.after {
				last := j.s.Now.Add(age)
				next := j.s.NextRead("o/r#1", last)
				if want < 0 != next.IsZero() || want >= 0 && next.Sub(last) != want {
					t.Errorf("after %s it is read again in %s, want %s", age, next.Sub(last), want)
				}
			}
		})
	}
}
