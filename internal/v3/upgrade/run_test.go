package upgrade

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

func (j *transferred) save(dir string) {
	j.t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, e := range j.log {
		if err := enc.Encode(e); err != nil {
			j.t.Fatal(err)
		}
	}
	// The writer was stopped in the middle of an append.
	b.WriteString(`{"at":"2026-12-01T10:`)
	if err := os.Mkdir(dir, 0700); err != nil {
		j.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), b.Bytes(), 0600); err != nil {
		j.t.Fatal(err)
	}
}

func contents(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestRunPreviewsThenWritesOnce(t *testing.T) {
	root := t.TempDir()
	rule := func() v3.Rule { return v3.Rule{ID: "v2-1-1", Reviewers: required("coderabbit", "codex")} }
	a, b := newJournal(t, "o/a", nil, rule()), newJournal(t, "o/b", nil, rule())
	a.ask(a.see(1, 1), "codex", 100)
	b.see(1, 2)
	dirs := []string{filepath.Join(root, "a"), filepath.Join(root, "b")}
	a.save(dirs[0])
	b.save(dirs[1])
	state, err := json.Marshal(object{"v": 7, "rev": 3,
		// o/plain never left 2.x, and its review is still running.
		"rounds":       object{"o/plain#4": object{"repo": "o/plain", "pr": 4, "head": "abcdef123", "phase": "reviewing", "command_id": 9, "fired_at": at(1)}},
		"repo_aliases": object{"o/plane": "o/plain"},
		"holds":        object{"o/plain#5": object{"reason": "wait for the design"}},
		"enrolled": object{
			"o/a":     object{"enabled": false, "reason": fencePrefix + a.state.Imported.FenceID},
			"o/b":     object{"enabled": false, "reason": fencePrefix + b.state.Imported.FenceID},
			"o/plain": object{"enabled": true}, "o/off": object{"enabled": false, "reason": "archived"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var claimed []string
	o := Options{Env: map[string]string{"CRQ_REPO": "o/state", "CRQ_REPOS": "o/plain", "CRQ_REQUIRED_BOTS": "coderabbitai[bot],chatgpt-codex-connector[bot]", "CRQ_COBOTS": ""},
		State: state, Journals: dirs, Into: filepath.Join(root, "new"),
		Claim: func(dir string) error { claimed = append(claimed, dir); return nil }, Unchanged: func() error { return nil }}
	before := contents(t, dirs[0]) + contents(t, dirs[1])

	plan, err := Run(o, at(30))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(o.Into); !os.IsNotExist(err) || plan.Applied || len(plan.Blockers) != 0 || len(plan.Changes) != 0 {
		t.Fatalf("preview: %+v, %v", plan, err)
	}
	if strings.Join(plan.Repositories, " ") != "o/a o/b o/plain" || plan.Kept.Holds["o/plain#5"] != "wait for the design" ||
		len(plan.Kept.Unanswered) != 1 || plan.Kept.Requests != 2 || plan.Kept.PullRequests != 4 {
		t.Fatalf("plan: %+v", plan)
	}

	noted := func(p *Plan, what string) bool {
		return slices.ContainsFunc(p.Notes, func(n string) bool { return strings.Contains(n, what) })
	}
	if !noted(plan, "switched off in 2 repositories") {
		t.Errorf("the writers' own permission is not mentioned: %q", plan.Notes)
	}
	o.Autofix = []string{"o/a", "o/b"}
	if plan, err := Run(o, at(30)); err != nil || noted(plan, "switched off") {
		t.Errorf("both were allowed: %q, %v", plan.Notes, err)
	}

	// A writer that still runs could post while we copy.
	o.Apply = true
	running, err := os.Open(filepath.Join(dirs[1], "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	_, _, release, err := journal.Freeze(dirs[1])
	if err != nil {
		t.Fatal(err)
	}
	if plan, err := Run(o, at(30)); err == nil || len(plan.Blockers) != 1 || !strings.Contains(plan.Blockers[0], "still in use") {
		t.Fatalf("migrated beside a running writer: %+v, %v", plan, err)
	}
	release()
	running.Close()

	// So could 2.x itself, unless somebody vouches that it is stopped.
	busy := o
	busy.State = bytes.Replace(state, []byte(`"rev":3`), []byte(`"rev":3,"host_reports":{"mac":{"host":"mac","role_seen":{"autofix":"2026-12-01T10:10:00Z","serve":"2026-12-01T10:29:00Z","autoreview":"2026-12-01T09:00:00Z"}}}`), 1)
	if plan, err := Run(busy, at(30)); err == nil || len(plan.Blockers) != 1 || !strings.Contains(plan.Blockers[0], "crq autofix on mac") {
		t.Fatalf("migrated beside a running service: %+v, %v", plan, err)
	}
	busy.Stopped, busy.Unchanged = true, func() error { return errors.New("the 2.x state changed") }
	if plan, err := Run(busy, at(30)); err == nil || len(plan.Blockers) != 0 || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("migrated a state that is no longer current: %+v, %v", plan, err)
	}
	busy.Unchanged = nil
	if _, err := Run(busy, at(30)); err == nil {
		t.Fatal("migrated from a saved file")
	}
	if _, err := os.Stat(o.Into); !os.IsNotExist(err) || len(claimed) != 0 {
		t.Fatal("a refused migration wrote something")
	}
	if plan, err = Run(o, at(30)); err != nil || !plan.Applied || len(claimed) != 1 || claimed[0] != o.Into {
		t.Fatalf("apply: %+v, %v", plan, err)
	}
	store, err := journal.Open(o.Into)
	if err != nil {
		t.Fatal(err)
	}
	store.Read(func(s *v3.State) {
		if s.CurrentRepo("o/plane") != "o/plain" || !s.Native() || !s.Owns("o/a") || !s.Owns("o/plain") || s.Owns("o/off") || len(s.Jobs) != 2 || len(s.PendingReviews()) != 1 {
			t.Errorf("new journal: %+v", s.Repos())
		}
	})
	store.Close()
	if contents(t, dirs[0])+contents(t, dirs[1]) != before {
		t.Fatal("the old journals changed")
	}
	if plan, err := Run(o, at(31)); err == nil || !strings.Contains(plan.Blockers[0], "not empty") {
		t.Fatalf("migrated twice: %v", err)
	}
}
