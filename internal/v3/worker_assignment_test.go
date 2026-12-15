package v3

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPublicationUsesAssignedEvidenceAfterReplay(t *testing.T) {
	for _, runner := range []string{"codex", "t3"} {
		t.Run(runner, func(t *testing.T) {
			m, p := dispatchFixture()
			p.Merge, p.Reason = "fix", "CI failed: build"
			p.Checks = []Check{{ID: "build", Name: "build", State: "fail"}}
			r := Review{Request: Request{p.Target, "bot"}, Observed: base, Body: "original text", Result: "findings", Findings: []Finding{{ID: "one", Title: "fix", Path: "file.go", Head: p.Head}}}
			claim := WorkEvent{Target: p.Target, Host: "host", Action: "claim", Runner: runner}
			start := WorkEvent{Target: p.Target, Host: "host", Action: "start", Receipt: 3}
			bind := WorkEvent{Target: p.Target, Host: "host", Action: "bind", Receipt: 3}
			if runner == "t3" {
				start.ProjectID = "project"
				bind.ThreadID = "thread"
			}
			finish := WorkEvent{Target: p.Target, Host: "host", Action: "finished", Receipt: 3, Commit: strings.Repeat("c", 40)}
			verify := finish
			verify.Action = "verify_publish"
			var log bytes.Buffer
			s := New()
			for i, e := range []Event{{Import: &m}, {Pull: &p, Snapshot: true, Reviews: []Review{r}}, {Work: &claim}, {Work: &start}, {Work: &bind}, {Work: &finish}} {
				e.At, e.Version = base.Add(time.Duration(i)*time.Second), JournalVersion
				if err := json.NewEncoder(&log).Encode(e); err != nil {
					t.Fatal(err)
				}
				apply(t, s, e)
			}
			for _, replay := range []bool{false, true} {
				if replay {
					var err error
					s, err = Replay(bytes.NewReader(log.Bytes()))
					if err != nil {
						t.Fatal(err)
					}
				}
				if _, err := s.VerifyPublish(verify, s.Now); err != nil {
					t.Fatal(err)
				}
				for _, change := range []string{"body", "check", "merge", "conflict", "finding"} {
					updated, edited := p, r
					switch change {
					case "body":
						edited.Body = "new observation with the same ID"
					case "check":
						updated.Checks = []Check{{ID: "test", Name: "unit", State: "fail"}}
					case "finding":
						edited.Findings = append(edited.Findings, Finding{ID: "new", Title: "second", Head: p.Head})
					case "merge":
						updated.Merge, updated.Reason = "fix", "new conflict"
					case "conflict":
						updated.Conflict = true // CI still supplies the display reason.
					}
					edited.Observed = s.Now
					apply(t, s, Event{Pull: &updated, Snapshot: true, Reviews: []Review{edited}})
					if _, err := s.VerifyPublish(verify, s.Now); err == nil || !strings.Contains(err.Error(), "changed since") {
						t.Fatalf("changed %s replay=%v accepted or unexpected refusal: %v", change, replay, err)
					}
					restore := r
					restore.Observed = s.Now
					apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{restore}})
					if change == "finding" {
						if _, err := s.VerifyPublish(verify, s.Now); err == nil {
							t.Fatal("a missing finding is not proof of resolution")
						}
						continue
					}
					if _, err := s.VerifyPublish(verify, s.Now); err != nil {
						t.Fatal(change, "restoring the exact original input should work", err)
					}
					if evidence := s.Jobs[p.Key()].FixEvidence(); len(evidence) != 1 || evidence[0].Body != r.Body {
						t.Fatal("stale evidence after edit and revert")
					}
				}
			}
		})
	}
}

func TestReopenedThreadRequiresAnotherAssignment(t *testing.T) {
	m, p := dispatchFixture()
	p.Threads = map[string]bool{"thread:1": false, "thread:2": false}
	both := []Finding{{ID: "thread:1", Title: "one"}, {ID: "thread:2", Title: "two"}}
	r := Review{Request: Request{p.Target, "bot"}, Observed: base, Result: "findings", Findings: both}
	s := New()
	apply(t, s, Event{Version: JournalVersion, At: base, Import: &m})
	observe := func() {
		apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: []Review{r}})
	}
	observe()
	w := WorkEvent{Target: p.Target, Host: "host", Runner: "codex", Action: "claim"}
	w.Receipt = apply(t, s, Event{Version: JournalVersion, Work: &w})
	w.Runner = ""
	for _, action := range []string{"start", "bind", "finished"} {
		w.Action = action
		if action == "finished" {
			w.Commit = strings.Repeat("c", 40)
		}
		apply(t, s, Event{Version: JournalVersion, Work: &w})
	}
	w.Action = "verify_publish"
	p.Threads = map[string]bool{"thread:1": true, "thread:2": false}
	r.Findings = both[1:]
	observe()
	if _, err := s.VerifyPublish(w, s.Now); err != nil {
		t.Fatal("the remaining finding was covered", err)
	}
	p.Threads = map[string]bool{"thread:1": false, "thread:2": false}
	r.Findings = both
	observe()
	if _, err := s.VerifyPublish(w, s.Now); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Fatal("reopened thread was covered by an obsolete assignment", err)
	}
}

func TestWorkerPublicationUpgradeAndCarriedThread(t *testing.T) {
	m, p := dispatchFixture()
	p.Threads = map[string]bool{"thread:1": false}
	f := Finding{ID: "thread:1", Title: "fix", Path: "file.go", Line: 3}
	r := Review{Request: Request{p.Target, "bot"}, Observed: base, Result: "findings", Findings: []Finding{f}}
	commit := strings.Repeat("c", 40)
	trace := func(startVersion, grantVersion uint8) (*State, error) {
		t.Helper()
		var log bytes.Buffer
		add := func(e Event) {
			t.Helper()
			e.At = base
			if err := json.NewEncoder(&log).Encode(e); err != nil {
				t.Fatal(err)
			}
		}
		add(Event{Version: startVersion, Import: &m})
		add(Event{Version: startVersion, Pull: &p, Snapshot: true, Reviews: []Review{r}})
		for _, w := range []WorkEvent{
			{Action: "claim", Runner: "t3"}, {Action: "start", Receipt: 3, ProjectID: "project"},
			{Action: "bind", Receipt: 3, ThreadID: "thread"}, {Action: "finished", Receipt: 3, Commit: commit},
			{Action: "begin_publish", Receipt: 3, Commit: commit},
		} {
			w.Host, w.Target = "host", p.Target
			if w.Action == "begin_publish" {
				startVersion = grantVersion
			}
			add(Event{Version: startVersion, Work: &w})
		}
		return Replay(&log)
	}
	for _, previous := range []uint8{4, 5} {
		if _, err := trace(previous, previous); err != nil {
			t.Fatal("could not recover the historical publication", err)
		}
		if _, err := trace(previous, JournalVersion); err == nil || !strings.Contains(err.Error(), "assignment tracking") {
			t.Fatal("issued a new publication without the original evidence", err)
		}
	}
	s, err := trace(JournalVersion, JournalVersion)
	if err != nil {
		t.Fatal(err)
	}
	original := p.Target
	p.Head = commit
	r.Head, r.Observed, r.Result, r.Findings = commit, base.Add(time.Second), "clean", nil
	f.Title, f.Line = "carried forward", 7
	carried := Review{Request: r.Request, Observed: base, Unbound: true, Result: "findings", Findings: []Finding{f}}
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: []Review{carried, r}})
	apply(t, s, Event{Version: JournalVersion, Work: &WorkEvent{Target: original, Host: "host", Action: "ack", Receipt: 3}})
	// A later snapshot can omit the thread without proving it was resolved.
	p.Threads = nil
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: []Review{r}})
	d := why(t, s, p.Target, s.Now, "fix")
	if !strings.Contains(d.AutofixBlocked, "outstanding thread") ||
		s.Check(Event{At: s.Now, Version: JournalVersion, Work: &WorkEvent{Target: p.Target, Host: "host", Action: "claim", Runner: "codex"}}) == nil {
		t.Fatal("a fresh answer elsewhere let another worker repeat the published fix")
	}
}

func TestCodexCannotBindOrResumeOutsideItsLease(t *testing.T) {
	m, p := dispatchFixture()
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	r := Review{Request: Request{p.Target, "bot"}, Observed: base, Result: "findings", Findings: []Finding{{ID: "one", Title: "fix", Path: "file.go", Head: p.Head}}}
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{r}})
	claim := WorkEvent{Target: p.Target, Host: "host", Runner: "codex", Action: "claim"}
	if err := s.Check(Event{At: s.Now, Version: 5, Work: &claim}); err == nil {
		t.Fatal("accepted a local worker before assignment tracking")
	}
	id := apply(t, s, Event{Version: JournalVersion, Work: &claim})
	e := WorkEvent{Target: p.Target, Host: "host", Receipt: id, Action: "start"}
	reject := func(w WorkEvent, at time.Time) {
		t.Helper()
		if s.Check(Event{Version: JournalVersion, Work: &w, At: at}) == nil {
			t.Fatalf("accepted %s at %v", w.Action, at)
		}
	}
	wrong := e
	wrong.ProjectID = "t3"
	reject(wrong, s.Now)
	apply(t, s, Event{Version: JournalVersion, Work: &e})
	e.Action = "bind"
	reject(e, s.Now.Add(WorkLease))
	wrong = e
	wrong.ThreadID = "another"
	reject(wrong, s.Now)
	apply(t, s, Event{Version: JournalVersion, Work: &e})
	for _, a := range []string{"bind", "start", "question", "recovery", "draining"} {
		e.Action = a
		reject(e, s.Now)
	}
	e.Action = "heartbeat"
	reject(e, s.Now.Add(WorkLease))
	e.Action = "cancel"
	apply(t, s, Event{Version: JournalVersion, Work: &e})
	e.Action = "finished"
	reject(e, s.Now)
	e.Action = "canceled"
	apply(t, s, Event{Version: JournalVersion, Work: &e})
	if w := s.Jobs[p.Key()].Work; w.Attempts != 1 || !w.CancelRequested || w.Acknowledged {
		t.Fatal(w)
	}
}
