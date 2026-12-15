//go:build linux || darwin

package journal

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func openStore(t *testing.T, dir string) *Store {
	t.Helper()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func TestJournalRequiresPrivateDirectory(t *testing.T) {
	for _, mode := range []os.FileMode{0755, 0750, 0711, 0707} {
		dir := t.TempDir()
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		if store, err := Open(dir); err == nil {
			store.Close()
			t.Fatalf("accepted directory with mode %04o", mode)
		}
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		openStore(t, dir)
	}
}

func TestOneHandoffSurvivesRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private", "journal")
	s := openStore(t, dir)
	if other, err := Open(dir); err == nil {
		other.Close()
		t.Fatal("second writer acquired the journal")
	}
	policy := &v3.Policy{
		Reviewers: map[string]v3.Reviewer{"local": {Model: "one"}},
		Rules:     []v3.Rule{{ID: "all", Reviewers: map[string]v3.Selection{"local": {Mode: "required"}}}},
	}
	target := v3.Target{Repo: "owner/repo", PR: 3, Head: "abc123456"}
	pull := &v3.Pull{Target: target, Labels: []string{"docs"}, Merge: "ready"}
	for _, e := range []v3.Event{{Policy: policy}, {Pull: pull}} {
		if err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	// Caller-owned buffers may be reused immediately.
	delete(policy.Reviewers, "local")
	pull.Labels[0] = "changed"
	s.Read(func(st *v3.State) {
		if st.Jobs[target.Key()].Pull.Labels[0] != "docs" {
			t.Error("stored pull aliases input")
		}
	})

	noWork := errors.New("no work")
	const workers = 4
	errs := make(chan error, workers)
	for range workers {
		go func() {
			id, err := s.Update(func(st *v3.State, now time.Time) (v3.Event, error) {
				next := st.Next("local", now)
				if next == nil {
					return v3.Event{}, noWork
				}
				return v3.Event{Request: &next.Request}, nil
			})
			if err == nil && id != 3 || err != nil && id != 0 {
				t.Errorf("receipt %d for update: %v", id, err)
			}
			errs <- err
		}()
	}
	granted := 0
	for range workers {
		switch err := <-errs; err {
		case nil:
			granted++
		case noWork:
		default:
			t.Error(err)
		}
	}
	if granted != 1 {
		t.Fatalf("granted %d requests", granted)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir)
	req := &v3.Request{Target: target, Reviewer: "local"}
	if err := s.Apply(v3.Event{Request: req}); err == nil {
		t.Fatal("duplicate handoff accepted after restart")
	}
	s.Read(func(st *v3.State) {
		if st.Seq != 3 || st.Next("local", st.Now) != nil {
			t.Errorf("unexpected replay state after %d records", st.Seq)
		}
	})
	log := filepath.Join(dir, "events.jsonl")
	info, err := os.Stat(log)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("journal permissions: %v %v", info, err)
	}
	data, err := os.ReadFile(log)
	if err != nil || bytes.Count(data, []byte{'\n'}) != 3 {
		t.Fatalf("unexpected journal: %q %v", data, err)
	}
}

func TestRestoreLegacyStackHandoff(t *testing.T) {
	const prefix = `{"at":"2026-01-01T00:00:00Z","policy":{"reviewers":{"bot":{"model":"m","estimate_cents":5}},"rules":[{"id":"all","budget_cents":20,"reviewers":{"bot":{"mode":"required"}}}]}}
{"at":"2026-01-01T00:01:00Z","pull":{"repo":"o/r","pr":1,"head":"abc","stack":"7","base_branch":"main","base_head":"base"}}
`
	const take = `{"at":"2026-01-01T00:02:00Z","request":{"repo":"o/r","pr":1,"head":"abc","reviewer":"bot"}}
`
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "events.jsonl")
	if err := os.WriteFile(path, []byte(prefix+take), 0600); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, dir)
	s.Read(func(st *v3.State) {
		d, err := st.Why("o/r", 1, st.Now)
		pending := st.PendingReviews()
		if err != nil || !d.Unverified || len(pending) != 1 || pending[0].Handoff != 3 || st.Usage["all"] != 5 {
			t.Fatal("lost legacy receipt or trusted the missing root", d, pending, err)
		}
	})
	if err := s.Apply(v3.Event{Tick: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(v3.Event{Version: 1, Tick: true}); err == nil {
		t.Fatal("accepted a version downgrade that would prevent reopening")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	var appended v3.Event
	if err != nil || !bytes.HasPrefix(data, []byte(prefix+take)) ||
		v3.Decode(data[len(prefix+take):], &appended) != nil || !appended.Tick || appended.Version != v3.JournalVersion {
		t.Fatal("new append rewrote history or omitted its version", string(data), err)
	}
	openStore(t, dir)
	strict := bytes.Replace([]byte(prefix+take), []byte(`"request":`), []byte(`"version":1,"request":`), 1)
	if _, err := v3.Replay(bytes.NewReader(strict)); err == nil {
		t.Fatal("new-format handoff bypassed stack verification")
	}
	if _, err := v3.Replay(bytes.NewReader(append(data, []byte(`{"at":"2099-01-01T00:00:00Z","tick":true}`)...))); err == nil {
		t.Fatal("accepted a journal downgrade")
	}
}

func TestUpdateReadsOnlyItsOwnDurableProjection(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "journal"))
	var seen uint64
	seq, err := s.UpdateAndRead(func(*v3.State, time.Time) (v3.Event, error) {
		return v3.Event{Tick: true}, nil
	}, func(st *v3.State) {
		if s.mu.TryRLock() {
			s.mu.RUnlock()
			t.Fatal("another observation can interleave before the reply")
		}
		seen = st.Seq
	})
	if err != nil || seq != 1 || seen != seq {
		t.Fatal(seq, seen, err)
	}
}

func TestFailedSyncStopsHandoffs(t *testing.T) {
	// A pipe accepts bytes but cannot sync them. The outcome of the write is
	// uncertain, so neither a live claim nor another selection is safe.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := &Store{file: w, state: v3.New()}
	defer s.Close()
	_, failure := s.UpdateAndRead(func(*v3.State, time.Time) (v3.Event, error) {
		return v3.Event{Tick: true}, nil
	}, func(*v3.State) { t.Fatal("read an unsynced assignment") })
	if failure == nil || s.state.Seq != 0 {
		t.Fatal("unsynced event reached the projection")
	}
	_, err = s.Update(func(*v3.State, time.Time) (v3.Event, error) {
		t.Fatal("selection ran before recovery")
		return v3.Event{}, nil
	})
	if !errors.Is(err, failure) {
		t.Errorf("lost original write failure: %v", err)
	}
}

func TestOpenRequiresSyncableAncestors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open directories without read permission")
	}
	parent := filepath.Join(t.TempDir(), "parent")
	dir := filepath.Join(parent, "journal")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0700) })
	store, err := Open(dir)
	if store != nil {
		store.Close()
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("opened without syncing an ancestor: %v", err)
	}
}

func TestRecoveryOnlyRepairsAnInterruptedAppend(t *testing.T) {
	const first = `{"at":"2026-10-01T00:00:00Z","tick":true}` + "\n"
	const second = `{"at":"2026-10-01T00:01:00Z","tick":true}`
	for _, tc := range []struct {
		name string
		tail string
		want string // empty means fail closed without changing any bytes
	}{
		{"partial JSON", second[:25], first},
		{"missing newline", second, first + second + "\n"},
		{"corrupt complete line", second[:25] + "\n", ""},
		{"junk", "bad!", ""},
		{"future field", `{"at":"2026-10-01T00:01:00Z","tick":true,"new":1}`, ""},
		{"malformed before partial", "{}\n" + second[:25], ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "events.jsonl")
			if err := os.WriteFile(path, []byte(first+tc.tail), 0600); err != nil {
				t.Fatal(err)
			}
			store, err := Open(dir)
			if store != nil {
				store.Close()
			}
			want := tc.want
			if want == "" {
				if err == nil {
					t.Fatal("accepted invalid log")
				}
				want = first + tc.tail
			} else if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != want {
				t.Fatalf("got %q, %v; want %q", data, err, want)
			}
		})
	}
}
