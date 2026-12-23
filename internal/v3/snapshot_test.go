package v3

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// restored sends a state through the written form of its snapshot, as a
// trimmed journal does, and fails unless nothing at all was lost. A decision
// reads only the state, so an equal state decides equally at any later time.
func restored(t testing.TB, s *State) *State {
	t.Helper()
	n, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	next, err := decodeSnapshot(t, n).Restore()
	if err != nil {
		t.Fatal(err)
	}
	next.version = s.version // the record holding a snapshot has its own
	if diff := stateDiff(s, next); diff != "" {
		t.Fatalf("snapshot at sequence %d lost state: %s", s.Seq, diff)
	}
	return next
}

func decodeSnapshot(t testing.TB, n *Snapshot) *Snapshot {
	t.Helper()
	data, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	var out Snapshot
	if err := Decode(data, &out); err != nil {
		t.Fatal(err)
	}
	return &out
}

// stateDiff also compares which work grants are the same grant, since one
// acknowledgement has to reach every job that holds it.
func stateDiff(a, b *State) string {
	x, y := reflect.ValueOf(a).Elem(), reflect.ValueOf(b).Elem()
	for i := range x.NumField() {
		if name := x.Type().Field(i).Name; name != "Jobs" && !reflect.DeepEqual(field(x, i), field(y, i)) {
			return fmt.Sprintf("%s was %+v, now %+v", name, field(x, i), field(y, i))
		}
	}
	if !slices.Equal(a.Keys(), b.Keys()) {
		return "different jobs"
	}
	for key, j := range a.Jobs {
		k := b.Jobs[key]
		x, y := reflect.ValueOf(j).Elem(), reflect.ValueOf(k).Elem()
		for i := range x.NumField() {
			if !reflect.DeepEqual(field(x, i), field(y, i)) {
				return fmt.Sprintf("%s %s was %+v, now %+v", key, x.Type().Field(i).Name, field(x, i), field(y, i))
			}
		}
		if (j.lastStack != nil && j.lastStack == j.Work) != (k.lastStack != nil && k.lastStack == k.Work) {
			return key + " split its stack grant"
		}
		if j.childGrant != nil && k.childGrant != b.Jobs[k.childGrant.Key()].Work {
			return key + " split its child's grant"
		}
	}
	return ""
}

func field(v reflect.Value, i int) any { return settable(v.Field(i)).Interface() }

func settable(v reflect.Value) reflect.Value {
	return reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
}

// fill gives every field below v a value of its own, unexported ones too.
func fill(t *testing.T, v reflect.Value, n *int) {
	*n++
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(t, v.Elem(), n)
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			v.Set(reflect.ValueOf(base.Add(time.Duration(*n) * time.Second)))
			return
		}
		for i := range v.NumField() {
			fill(t, settable(v.Field(i)), n)
		}
	case reflect.Map:
		key, val := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(t, key, n)
		fill(t, val, n)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, val)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(t, v.Index(0), n)
	case reflect.String:
		v.SetString(fmt.Sprintf("s%d", *n))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(int64(*n))
	case reflect.Uint8:
		v.SetUint(JournalVersion)
	case reflect.Uint64:
		v.SetUint(uint64(*n))
	default:
		t.Fatalf("a snapshot cannot hold %s", v.Type())
	}
}

// A field added anywhere in the projection makes this fail until the
// snapshot carries it.
func TestSnapshotCoversTheProjection(t *testing.T) {
	s, n := &State{}, 0
	fill(t, reflect.ValueOf(s).Elem(), &n)
	s.legacy = false // only replay's historical scheduler, never written
	s.batching = nil // only while one record is applied
	// Restoring derives these. Give them the values they are derived from.
	var j *Job
	for _, j = range s.Jobs {
	}
	s.Jobs = map[string]*Job{j.Pull.Key(): j}
	j.seen = map[evidenceKey][]int{j.History[0].evidenceKey(): {0}}
	for _, f := range j.open {
		j.open = map[findingKey]Finding{{f.Head, f.ID}: f}
	}
	s.reports[0].Grant.Target, j.lastReport = j.Pull.Target, 1
	j.Work.Target, j.childGrant = j.Pull.Target, j.Work
	for _, c := range s.commands {
		s.commands = map[uint64]Command{c.Handoff: c}
		s.latestCommand = map[Request]uint64{c.Request: c.Handoff}
	}
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if diff := stateDiff(s, decodeSnapshot(t, snap).state()); diff != "" {
		t.Fatal(diff)
	}
}

// checkTrace restores the state after every record in [from, to) and lets
// the restored one take the next record. It must accept what the replayed
// state accepted, refuse it the second time alike, and end up the same.
func checkTrace(t *testing.T, data []byte, from, to int) {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	var chain *State
	i := -1
	_, err := ReplayEach(bytes.NewReader(data), func(s *State) error {
		if i++; i < from || i >= to {
			return nil
		}
		var e Event
		if err := Decode(lines[i], &e); err != nil {
			return err
		}
		// Unversioned records replay under two schedulers. A snapshot is
		// always newer, so nothing unversioned can follow one.
		if chain != nil && e.Version != 0 {
			if err := chain.Check(e); err != nil {
				t.Fatalf("restored state refused record %d: %v", i+1, err)
			}
			chain.Accept(e)
			if diff := stateDiff(s, chain); diff != "" {
				t.Fatalf("record %d diverged: %s", i+1, diff)
			}
			if a, b := fmt.Sprint(s.Check(e)), fmt.Sprint(chain.Check(e)); a != b {
				t.Fatalf("record %d again: %s, restored: %s", i+1, a, b)
			}
		}
		chain = restored(t, s)
		for _, later := range []time.Duration{0, 20 * time.Minute, 30 * 24 * time.Hour} {
			if at := s.Now.Add(later); len(data) < 1<<20 && !reflect.DeepEqual(s.Decisions(at), chain.Decisions(at)) {
				t.Fatalf("record %d decides differently %s later", i+1, later)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotContinuesEveryTrace(t *testing.T) {
	var files []string
	for _, pattern := range []string{"testdata/audit/*.jsonl", "../../examples/v3/*.jsonl"} {
		found, err := filepath.Glob(pattern)
		if err != nil || len(found) == 0 {
			t.Fatal("missing traces", pattern, err)
		}
		files = append(files, found...)
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			checkTrace(t, data, 0, 1<<30)
			checkTrimmed(t, data, 0, 1<<30)
		})
	}
}

// Set CRQ_V3_JOURNALS to a comma-separated list of private copies to prove
// the same on real history. Each is checked in four parts.
func TestSnapshotContinuesPrivateJournals(t *testing.T) {
	list := os.Getenv("CRQ_V3_JOURNALS")
	if list == "" {
		t.Skip("no private journals named")
	}
	for _, file := range strings.Split(list, ",") {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		n := bytes.Count(data, []byte("\n"))
		for part := range 4 {
			t.Run(fmt.Sprintf("%s/%d", filepath.Base(filepath.Dir(file)), part), func(t *testing.T) {
				t.Parallel()
				checkTrace(t, data, max(0, part*n/4-1), (part+1)*n/4)
				checkTrimmed(t, data, max(0, part*n/4-1), (part+1)*n/4)
			})
		}
	}
}

// checkTrimmed runs a second state that is trimmed every few records beside
// the replayed one. Whatever still matters must stay the same: each later
// record is accepted, open pull requests decide alike, and nothing that was
// spent, sent or reserved is forgotten. Old journals never recorded a merge,
// so a pull request that stays closed counts as merged long ago.
func checkTrimmed(t *testing.T, data []byte, from, to int) {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	events := make([]Event, len(lines))
	reopens := map[string]int{} // last record that shows it open
	for i, line := range lines {
		if err := Decode(line, &events[i]); err != nil {
			t.Fatal(err)
		}
		if p := events[i].Pull; p != nil && !p.Closed {
			reopens[p.Key()] = i
		}
	}
	var trimmed *State
	i, dropped := -1, 0
	_, err := ReplayEach(bytes.NewReader(data), func(s *State) error {
		if i++; i < from || i >= to || events[i].Version == 0 {
			return nil
		}
		if trimmed == nil {
			trimmed = restored(t, s)
		} else {
			if err := trimmed.Check(events[i]); err != nil {
				t.Fatalf("trimmed state refused record %d: %v", i+1, err)
			}
			trimmed.Accept(events[i])
		}
		for key, j := range trimmed.Jobs {
			if j.Pull.Closed && !j.Unverified && reopens[key] < i {
				j.Pull.Merged, j.changed = true, time.Time{}
			}
		}
		if i%7 == 0 {
			n, err := trimmed.Snapshot()
			if err != nil {
				return err
			}
			before := len(n.Jobs)
			n.Trim()
			dropped += before - len(n.Jobs)
			if trimmed, err = decodeSnapshot(t, n).Restore(); err != nil {
				return err
			}
		}
		if i%3 != 0 {
			return nil
		}
		for _, later := range []time.Duration{0, time.Hour} {
			at := s.Now.Add(later)
			for key, j := range s.Jobs {
				if j.Pull.Closed {
					continue
				}
				a, _ := s.Why(j.Pull.Repo, j.Pull.PR, at)
				b, err := trimmed.Why(j.Pull.Repo, j.Pull.PR, at)
				if err != nil || !reflect.DeepEqual(a, b) {
					t.Fatalf("record %d: %s was\n%+v\nnow %v\n%+v", i+1, key, a, err, b)
				}
			}
			for name := range s.Policy.Reviewers {
				if a, b := s.NextCommand(name, at), trimmed.NextCommand(name, at); !reflect.DeepEqual(a, b) {
					t.Fatalf("record %d: next %s command was %+v, now %+v", i+1, name, a, b)
				}
				if a, b := s.occupied(at)[name], trimmed.occupied(at)[name]; a != b {
					t.Fatalf("record %d: %s slots were %+v, now %+v", i+1, name, a, b)
				}
			}
		}
		if s.Seq != trimmed.Seq || !reflect.DeepEqual(s.Usage, trimmed.Usage) || !reflect.DeepEqual(s.Last, trimmed.Last) ||
			!reflect.DeepEqual(s.Until, trimmed.Until) || !reflect.DeepEqual(s.weeklyFires, trimmed.weeklyFires) {
			t.Fatalf("record %d: spend or cooldowns changed", i+1)
		}
		for id, c := range s.commands {
			if _, kept := trimmed.commands[id]; !kept && c.Unconfirmed() {
				t.Fatalf("record %d: lost the unconfirmed send %d", i+1, id)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("retired %d pull requests", dropped)
}

func trimmed(t *testing.T, s *State) *State {
	t.Helper()
	n, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	n.Trim()
	next, err := decodeSnapshot(t, n).Restore()
	if err != nil {
		t.Fatal(err)
	}
	return next
}

func TestTrimRetiresOnlySettledMergedPullRequests(t *testing.T) {
	full := strings.Repeat("a", 40)
	target := Target{"o/r", 1, full}
	req := Request{target, "bot"}
	merged := Pull{Target: target, HeadRepo: "o/r", Closed: true, Merged: true}
	closed := merged
	closed.Merged = false
	open := closed
	open.Closed, open.Merge = false, "ready"
	second := open
	second.PR = 2
	fence := func() *Import {
		m := pilotSeed()
		m.FenceID, m.WriterHost, m.PrimaryEpoch = "pilot", "host", 1
		m.Policy.Reviewers["bot"] = Reviewer{Login: "bot[bot]", Command: "review", Slots: 1}
		return &m
	}
	shared := fence()
	shared.PrimaryEpoch, shared.SharedPrimary, shared.InflightTimeout = 0, true, Duration(time.Hour)
	quiet := Event{At: base.Add(KeepMerged + time.Hour), Tick: true}
	posted := func(status string) *Delivery {
		return &Delivery{Handoff: 3, Status: status, CommentID: 7, Actor: "me", CreatedAt: base.Add(30 * time.Second)}
	}
	manual := func(action string, receipt uint64) *WorkEvent {
		e := &WorkEvent{Target: target, Action: action, Host: "host", Receipt: receipt}
		if receipt == 0 {
			e.Runner = "manual"
		}
		return e
	}
	findings := Event{Pull: &open, Snapshot: true, Reviews: []Review{{Request: req, Result: "findings", Observed: base, Findings: []Finding{{ID: "f", Title: "bug"}}}}}
	for _, tc := range []struct {
		name   string
		events []Event
		kept   bool
	}{
		{"merged and quiet", []Event{{Policy: fixPolicy()}, {Pull: &open, Snapshot: true}, {Pull: &merged, Snapshot: true}, quiet}, false},
		{"merged recently", []Event{{Policy: fixPolicy()}, {Pull: &open, Snapshot: true}, {Pull: &merged, Snapshot: true},
			{At: base.Add(KeepMerged - time.Hour), Tick: true}}, true},
		{"closed without a merge", []Event{{Policy: fixPolicy()}, {Pull: &open, Snapshot: true}, {Pull: &closed, Snapshot: true}, quiet}, true},
		{"on hold", []Event{{Policy: fixPolicy()}, {Pull: &open, Snapshot: true}, {Hold: &Hold{Target: target, Reason: "wait"}},
			{Pull: &merged, Snapshot: true}, quiet}, true},
		{"open claim", []Event{{Policy: fixPolicy()}, findings, {Work: manual("claim", 0)}, {Pull: &merged, Snapshot: true}, quiet}, true},
		{"claim just settled", []Event{{Policy: fixPolicy()}, findings, {Work: manual("claim", 0)}, {Pull: &merged, Snapshot: true}, quiet,
			{Work: manual("finished", 3)}, {Work: manual("ack", 3)}}, true},
		{"held slot", []Event{{Policy: &Policy{Reviewers: fixPolicy().Reviewers, Rules: []Rule{{ID: "all", Deadline: new(Duration), Reviewers: fixPolicy().Rules[0].Reviewers}}}},
			{Pull: &open, Snapshot: true}, {Request: &req}, {Pull: &merged, Snapshot: true}, quiet}, true},
		{"unanswered", []Event{{Policy: fixPolicy()}, {Pull: &open, Snapshot: true}, {Request: &req, RequestID: "id"}, {Pull: &merged, Snapshot: true}, quiet}, false},
		{"unconfirmed send", []Event{{Import: fence()}, {Pull: &open, Snapshot: true}, {Reserve: &req}, {Pull: &merged, Snapshot: true}, quiet}, true},
		{"confirmed send", []Event{{Import: fence()}, {Pull: &open, Snapshot: true}, {Reserve: &req},
			{At: base.Add(time.Minute), Delivery: posted("posted")}, {Pull: &merged, Snapshot: true}, quiet}, false},
		{"earlier send on a shared account", []Event{{Import: shared}, {Pull: &open, Snapshot: true}, {Reserve: &req},
			{At: base.Add(time.Minute), Delivery: posted("posted")}, {Pull: &merged, Snapshot: true}, quiet,
			{Pull: &second, Snapshot: true}, {Reserve: &Request{second.Target, "bot"}}}, true},
		{"send just recovered", []Event{{Import: fence()}, {Pull: &open, Snapshot: true}, {Reserve: &req},
			{Delivery: &Delivery{Handoff: 3, Status: "uncertain", Reason: "lost reply"}}, {Pull: &merged, Snapshot: true}, quiet, {Delivery: posted("adopted")}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New()
			for i, e := range tc.events {
				e.Version = JournalVersion
				if i == 0 {
					e.At = base
				}
				apply(t, s, e)
			}
			next := trimmed(t, s)
			if (next.Jobs[target.Key()] != nil) != tc.kept {
				t.Fatalf("kept=%v", !tc.kept)
			}
			if !tc.kept && len(next.PendingReviews())+len(next.commands)+len(next.inFlight) != 0 {
				t.Fatal("left obligations without their pull request")
			}
			if !reflect.DeepEqual(next.receipts, s.receipts) {
				t.Fatal("a late retry of a request ID would take other work")
			}
			if !reflect.DeepEqual(next.Last, s.Last) || !reflect.DeepEqual(next.Usage, s.Usage) || next.Seq != s.Seq {
				t.Fatal("trimming refunded a review or reused its receipt")
			}
			if s.Jobs[target.Key()] == nil {
				t.Fatal("trimming changed the state it was taken from")
			}
		})
	}
}

// A closed pull request can reopen on the same commit. What it forgot was
// text, so nobody is asked again and the once-per-PR answer still counts.
func TestReopenedPullRequestRemembersItsReviews(t *testing.T) {
	policy := fixPolicy()
	policy.Reviewers["once"] = Reviewer{Login: "once[bot]"}
	policy.Rules[0].Reviewers["once"] = Selection{Mode: "required", Once: true}
	p := Pull{Target: Target{"o/r", 1, "a"}, Merge: "ready", Checks: []Check{{Name: "test", State: "pass"}}}
	s := New()
	apply(t, s, Event{At: base, Policy: policy})
	seen := []Review{{Request: Request{p.Target, "once"}, Result: "clean", Observed: base, Body: "Looks good"}}
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: seen})
	req := Request{p.Target, "bot"}
	id := apply(t, s, Event{Request: &req})
	report := Review{Request: req, Handoff: id, Result: "findings", Body: "local report", Findings: []Finding{{ID: "f", Title: "bug"}}}
	apply(t, s, Event{Review: &report})
	apply(t, s, Event{Resolve: &Resolution{p.Target, "f", "intended"}})
	p.Closed = true
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: seen})

	next := trimmed(t, s)
	j := next.Jobs[p.Key()]
	if len(j.Pull.Checks) != 0 || j.History[0].Body != "" || j.observed[0].Body != "" || s.Jobs[p.Key()].History[0].Body == "" {
		t.Fatal("kept text that GitHub still has, or took it from the original")
	}
	if len(j.Resolutions) != 1 || j.History[1].Body != "local report" {
		t.Fatal("lost a ruling or a local worker's report")
	}
	p.Closed = false
	for _, st := range []*State{s, next} {
		apply(t, st, Event{Pull: &p, Snapshot: true, Reviews: seen})
		if err := st.Check(Event{At: st.Now, Version: JournalVersion, Review: &report}); err != nil {
			t.Fatal("a redelivered report is new", err)
		}
	}
	a, _ := s.Why("o/r", 1, s.Now)
	if b, err := next.Why("o/r", 1, s.Now); err != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("was %+v\nnow %+v (%v)", a, b, err)
	}
}

// A trim must see that an event touched its pull request. An operation that
// names a pull request but is missing from about would look like silence.
func TestEveryOperationMarksItsPullRequest(t *testing.T) {
	target, checked := Target{"o/r", 1, "a"}, 0
	for i := range reflect.TypeFor[Event]().NumField() {
		var e Event
		f := reflect.ValueOf(&e).Elem().Field(i)
		if f.Kind() != reflect.Pointer {
			continue
		}
		f.Set(reflect.New(f.Type().Elem()))
		op := f.Elem()
		if op.Type() != reflect.TypeFor[Target]() {
			if op = op.FieldByName("Target"); !op.IsValid() {
				continue
			}
		}
		op.Set(reflect.ValueOf(target))
		checked++
		if New().about(e) != target.Key() {
			t.Errorf("%s does not mark its pull request as changed", reflect.TypeFor[Event]().Field(i).Name)
		}
	}
	if checked < 10 {
		t.Fatal("found too few operations", checked)
	}
}

func TestTrimKeepsWhatReportsStillNeed(t *testing.T) {
	closed := Pull{Target: Target{"o/r", 1, "a"}, Closed: true}
	merged := closed
	merged.Merged = true
	text := []Review{{Request: Request{closed.Target, "bot"}, Result: "findings", Body: "first", CommentID: 9, Findings: []Finding{{ID: "f", Title: "bug"}}}}
	report := func(kind string, age time.Duration) []SnapshotReport {
		r := ReportRecord{Receipt: 1, Grant: ReportGrant{Target: closed.Target, Kind: kind}, ReservedAt: base.Add(-age), Outcome: &ReportOutcome{Status: "confirmed"}}
		if kind != "rerun" {
			r.Outcome.SummaryID = 5
		}
		return []SnapshotReport{{ReportRecord: r}}
	}
	posting := report("create", 0)
	posting[0].Outcome = nil
	refused := report("rerun", 0)
	refused[0].Outcome.Status = "blocked"
	for _, tc := range []struct {
		name    string
		pull    Pull
		reports []SnapshotReport
		kept    bool
	}{
		{"closed", closed, nil, true},
		{"merged with a published summary", merged, report("create", 0), false},
		{"merged while a summary is being posted", merged, posting, true},
		{"merged after a rerun GitHub still allows", merged, report("rerun", rerunLimit-time.Hour), true},
		{"merged after an old rerun", merged, report("rerun", rerunLimit), false},
		{"merged after a refused rerun", merged, refused, false},
	} {
		job := SnapshotJob{Pull: tc.pull, ObservedHead: "a", History: text}
		n := &Snapshot{Now: base, Reports: tc.reports, Jobs: []SnapshotJob{job}}
		n.Trim()
		if len(n.Jobs) == 1 != tc.kept || tc.kept && n.Jobs[0].History[0].Body != "" {
			t.Errorf("%s: %+v", tc.name, n.Jobs)
		}
		if tc.kept && len(n.Jobs[0].History[0].Findings) != 1 {
			t.Errorf("%s: a commit with findings now looks clean", tc.name)
		}
		job.Work = &SnapshotWork{Work: Work{Target: tc.pull.Target}}
		n = &Snapshot{Now: base, Jobs: []SnapshotJob{job}}
		n.Trim()
		if len(n.Jobs) != 1 || n.Jobs[0].History[0].Body == "" {
			t.Errorf("%s: an open claim lost the text it was given", tc.name)
		}
	}
}
