//go:build linux || darwin

package journal

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func TestJournalTrimsItselfAndKeepsItsReceipts(t *testing.T) {
	dir := privateDir(t, nil)
	s := openStore(t, dir)
	target := v3.Target{Repo: "owner/repo", PR: 1, Head: "a1"}
	req := v3.Request{Target: target, Reviewer: "local"}
	record(t, s, v3.Event{Policy: &trimPolicy}, v3.Event{Pull: &v3.Pull{Target: target, Merge: "ready"}},
		v3.Event{Request: &req, RequestID: "take-1"}, observe(2, "b1", false))
	before := written(t, s)
	s.trimAt = 1
	record(t, s, v3.Event{Tick: true})
	names := files(t, dir)
	if len(names) != 2 || names[segmentName(0)] == "" || strings.Count(names[journalName], "\n") != 1 {
		t.Fatal("expected a snapshot and one segment", len(names))
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("second writer acquired the trimmed journal")
	}
	record(t, s, observe(2, "b2", false))
	live := written(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir)
	if written(t, s) != live || s.from != 5 || live == before {
		t.Fatal("a restart after trimming disagrees with the writer")
	}
	if err := s.Apply(v3.Event{Request: &req}); err == nil {
		t.Fatal("trimming forgot a handoff")
	}
	s.Read(func(st *v3.State) {
		if r, ok := st.Receipt("take-1"); !ok || r.Handoff != 3 || st.Seq != 6 {
			t.Fatal("lost the original receipt", r, st.Seq)
		}
	})
	if err := s.Apply(v3.Event{Restore: &v3.Snapshot{}}); err == nil {
		t.Fatal("a running journal accepted a snapshot")
	}
	// The segments put back in front give the whole history.
	var seqs []uint64
	in, err := Trace(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	end, err := v3.ReplayEach(in, func(st *v3.State) error { seqs = append(seqs, st.Seq); return nil })
	if err != nil || !slices.Equal(seqs, []uint64{1, 2, 3, 4, 5, 5, 6}) || end.Seq != 6 {
		t.Fatal("segments do not continue into the journal", seqs, err)
	}
}

// A trim can stop anywhere. Each state it can leave on disk has to open as
// the same journal, and the next trim has to finish the job.
func TestInterruptedTrimLosesNothing(t *testing.T) {
	dir := privateDir(t, nil)
	s := openStore(t, dir)
	record(t, s, v3.Event{Policy: &trimPolicy}, observe(1, "a", false), observe(2, "b", true), observe(3, "c", false))
	full := files(t, dir)[journalName]
	want := written(t, s)
	s.trim()
	if s.err != nil {
		t.Fatal(s.err)
	}
	trimmed := written(t, s)
	after := files(t, dir)
	segment, short := segmentName(0), after[journalName]
	if short == full || after[segment] == "" {
		t.Fatal("nothing was trimmed")
	}
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"segment half written": {map[string]string{journalName: full, segment + ".new": after[segment][:20]}, want},
		"segment written":      {map[string]string{journalName: full, segment: after[segment]}, want},
		"journal half written": {map[string]string{journalName: full, segment: after[segment], journalName + ".new": short[:200]}, want},
		"journal not moved":    {map[string]string{journalName: full, segment: after[segment], journalName + ".new": short}, want},
		"journal moved":        {map[string]string{journalName: short, segment: after[segment]}, trimmed},
	} {
		t.Run(name, func(t *testing.T) {
			dir := privateDir(t, tc.files)
			s := openStore(t, dir)
			if got := written(t, s); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
			s.trimAt = 1
			record(t, s, v3.Event{Tick: true})
			if s.err != nil || s.size > int64(len(short))+100 {
				t.Fatal("the next trim did not finish", s.size, s.err)
			}
			for name := range files(t, dir) {
				if strings.HasSuffix(name, ".new") {
					t.Fatal("left behind", name)
				}
			}
			in, err := Trace(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			if end, err := v3.Replay(in); err != nil || end.Seq != 5 {
				t.Fatal("retained history has a gap or an overlap", err)
			}
		})
	}
	// A damaged snapshot must never open as an empty journal.
	broken := privateDir(t, map[string]string{journalName: short[:len(short)/2]})
	if s, err := Open(broken); err == nil {
		s.Close()
		t.Fatal("opened half a snapshot")
	}
	if files(t, broken)[journalName] != short[:len(short)/2] {
		t.Fatal("changed a damaged journal")
	}
}

func TestFailedTrimKeepsRecording(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	dir := privateDir(t, nil)
	s := openStore(t, dir)
	record(t, s, v3.Event{Policy: &trimPolicy}, observe(1, "a", false))
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	s.trimAt = 1
	record(t, s, v3.Event{Tick: true}, v3.Event{Tick: true})
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if got := files(t, dir); len(got) != 1 || strings.Count(got[journalName], "\n") != 4 || s.trimAt <= s.size {
		t.Fatal("a failed trim lost records or retries on every write", len(got), s.trimAt)
	}
	live := written(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s = openStore(t, dir); written(t, s) != live {
		t.Fatal("a failed trim changed the journal")
	}
}

func TestTrimKeepsABoundedHistory(t *testing.T) {
	parent := t.TempDir()
	dir, other := filepath.Join(parent, "writer[1]"), filepath.Join(parent, "writer1", segmentName(0))
	if err := os.Mkdir(filepath.Dir(other), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, nil, 0600); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, dir)
	record(t, s, v3.Event{Policy: &trimPolicy})
	for i := range keepSegments + 3 {
		s.trimAt = 1
		record(t, s, observe(1, fmt.Sprintf("head%d", i), false))
	}
	names := files(t, dir)
	if len(names) != keepSegments+1 || names[segmentName(0)] != "" || names[segmentName(keepSegments+3)] == "" {
		t.Fatal("wrong segments kept", len(names))
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("pruned another writer's history", err)
	}
	in, err := Trace(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	var first uint64
	end, err := v3.ReplayEach(in, func(st *v3.State) error {
		if first == 0 {
			first = st.Seq
		}
		return nil
	})
	if err != nil || first != 4 || end.Seq != keepSegments+4 {
		t.Fatal("retained history starts or ends in the wrong place", first, err)
	}
}
