//go:build linux || darwin

package journal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

var trimPolicy = v3.Policy{
	Reviewers: map[string]v3.Reviewer{"local": {Model: "one"}},
	Rules:     []v3.Rule{{ID: "all", Reviewers: map[string]v3.Selection{"local": {Mode: "required"}}}},
}

func observe(pr int, head string, closed bool) v3.Event {
	target := v3.Target{Repo: "owner/repo", PR: pr, Head: head}
	return v3.Event{Pull: &v3.Pull{Target: target, Merge: "ready", Closed: closed, Merged: closed}, Snapshot: true,
		Reviews: []v3.Review{{Request: v3.Request{Target: target, Reviewer: "local"}, Result: "clean", Observed: time.Now().UTC(), Body: "Looks good at " + head}}}
}

func record(t *testing.T, s *Store, events ...v3.Event) {
	t.Helper()
	for _, e := range events {
		if err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
}

// written is everything the store knows, in its written form.
func written(t *testing.T, s *Store) string {
	t.Helper()
	var out string
	s.Read(func(st *v3.State) {
		snap, err := st.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		out = string(data)
	})
	return out
}

func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range list {
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name()] = string(data)
	}
	return out
}

func privateDir(t *testing.T, content map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range content {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCreateStartsAJournalFromASnapshot(t *testing.T) {
	old := openStore(t, privateDir(t, nil))
	record(t, old, v3.Event{Policy: &trimPolicy}, observe(1, "a", false))
	var snap *v3.Snapshot
	old.Read(func(st *v3.State) {
		var err error
		if snap, err = st.Snapshot(); err != nil {
			t.Fatal(err)
		}
	})
	snap.Seq = 40 // a merged journal starts past every receipt it takes over
	snap.Reports = []v3.SnapshotReport{{ReportRecord: v3.ReportRecord{Receipt: 2, Grant: v3.ReportGrant{Target: v3.Target{Repo: "owner/repo", PR: 1}}}}}
	dir := privateDir(t, nil)
	s, err := Create(dir, snap)
	if err != nil {
		t.Fatal(err)
	}
	s.Read(func(st *v3.State) {
		if now, err := st.Snapshot(); err != nil || !now.Reports[0].Restored {
			t.Fatal("a new writer can vouch for a report it did not send", err)
		}
	})
	seq, err := s.Update(func(*v3.State, time.Time) (v3.Event, error) { return v3.Event{Tick: true}, nil })
	if err != nil || seq != 41 {
		t.Fatal("journal does not continue from its snapshot", seq, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got := files(t, dir); len(got) != 1 {
		t.Fatal("a fresh journal has no older segment", len(got))
	}
	if _, err := Create(dir, snap); err == nil {
		t.Fatal("overwrote a journal")
	}
	snap.PolicyRevision = 41
	if _, err := Create(privateDir(t, nil), snap); err == nil {
		t.Fatal("started from a snapshot that is ahead of itself")
	}
	s = openStore(t, dir)
	s.Read(func(st *v3.State) {
		if st.Seq != 41 || st.Jobs["owner/repo#1"] == nil {
			t.Fatal("a restart lost the snapshot", st.Seq)
		}
	})
}
