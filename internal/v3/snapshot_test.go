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
// journal that starts with one does, and fails unless nothing at all was lost. A decision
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
			})
		}
	}
}
