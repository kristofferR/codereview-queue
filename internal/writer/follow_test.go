package writer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

// The SelfHQ timeline: Codex and Greptile required, a v2 edit to drop
// Greptile, and a credit notice Greptile posts once.
func TestWriterFollowsTheFleetRecord(t *testing.T) {
	ctx := t.Context()
	f, gw, baseline := pilotFleet(t)
	codex, greptile := catalog.Reviewers()["codex"].Login, catalog.Reviewers()["greptile"].Login
	require := func(required ...string) {
		t.Helper()
		if _, err := f.store.Update(ctx, func(st *crq.State) error {
			ov := st.Repos["o/r"]
			ov.Required, ov.CoBots = required, []string{codex, greptile}
			st.Repos["o/r"] = ov
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	require(codex, greptile)
	dir := filepath.Join(t.TempDir(), "pilot")
	result, err := f.take(ctx, dir, false, baseline, "", []string{"o/r"}, false)
	if err != nil {
		t.Fatal(err)
	}
	store, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := newControl(store)
	nothing := func(context.Context, []string, func(string, int)) error { return nil }
	if c.intake, err = intake.New(intake.Config{Repos: []string{"o/r"}}, nothing, func(context.Context, string, int) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := c.activate(ctx, dir, result.ID, []string{"o/r"}, func() (*fleet, error) { return f, nil }); err != nil {
		t.Fatal(err)
	}
	if err := c.observe(ctx, gw, "o/r", 1); err != nil {
		t.Fatal(err)
	}
	greptileStatus := func() v3.ReviewerStatus {
		t.Helper()
		var d v3.Decision
		c.store.Read(func(s *v3.State) { d, err = s.Why("o/r", 1, time.Now()) })
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range d.Reviewers {
			if r.Name == "greptile" {
				return r
			}
		}
		t.Fatalf("no greptile in %+v", d.Reviewers)
		return v3.ReviewerStatus{}
	}
	follow := func() {
		t.Helper()
		if err := c.followFleet(ctx); err != nil {
			t.Fatal(err)
		}
	}
	follow()
	if g := greptileStatus(); g.Mode != "required" || g.Rule == v3.FleetRuleID("o/r") {
		t.Fatalf("an unchanged fleet record rewrote the transfer: %+v", g)
	}

	// Dropping a requirement with crq reviewers set reaches the writer, and
	// the writer keeps asking the reviewers that remain.
	require(codex)
	if err := c.active.check(ctx, v3.Target{Repo: "o/r", PR: 1}, false); err != nil {
		t.Fatal("a requirement change stopped the writer:", err)
	}
	follow()
	if g := greptileStatus(); g.Mode != "optional" || g.Rule != v3.FleetRuleID("o/r") {
		t.Fatalf("the writer did not follow the fleet record: %+v", g)
	}
	require(codex, greptile)
	follow()
	if g := greptileStatus(); g.Mode != "required" {
		t.Fatalf("restoring the requirement did not reach the writer: %+v", g)
	}

	// Greptile's one credit notice marks its account out for every repository.
	notice, err := os.ReadFile("../../internal/dialect/testdata/greptile/credits-exhausted.md")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	gw.mu.Lock()
	gw.replies = append(gw.replies, map[string]any{"body": string(notice), "fullDatabaseId": "601",
		"createdAt": at, "updatedAt": at, "viewerDidAuthor": false,
		"author": map[string]string{"__typename": "Bot", "login": "greptile-apps"}})
	gw.mu.Unlock()
	if err := c.observe(ctx, gw, "o/r", 1); err != nil {
		t.Fatal(err)
	}
	st, err := f.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if note, out := st.AccountOut(greptile, "o/other"); !out || note.Evidence() != "o/r#1" || !note.At.Equal(at) {
		t.Fatalf("the notice did not mark the account out: %+v", st.CoUnable)
	}
	// Before the next pass journals it, the post-time check still refuses.
	var ask v3.Command
	ask.Request = v3.Request{Target: v3.Target{Repo: "o/r", PR: 1, Head: strings.Repeat("1", 40)}, Reviewer: "greptile"}
	ask.ReviewerConfig = catalog.Reviewers()["greptile"]
	if _, err := c.active.reviewer(ctx, ask); err == nil || !strings.Contains(err.Error(), "account is out") {
		t.Fatalf("a request to an out account passed the post-time check: %v", err)
	}
	follow()
	if g := greptileStatus(); g.Status != "waived" || g.Account == nil || g.Account.Evidence != "o/r#1" {
		t.Fatalf("an out account was not waived: %+v", g)
	}

	// Credits are back. Rereading the original notice does not undo that.
	if _, err := f.service.RestoreAccount(ctx, "greptile", "o"); err != nil {
		t.Fatal(err)
	}
	if err := c.observe(ctx, gw, "o/r", 1); err != nil {
		t.Fatal(err)
	}
	follow()
	if g := greptileStatus(); g.Status == "waived" || g.Account != nil {
		t.Fatalf("a restored account is still waived: %+v", g)
	}
	var seq uint64
	c.store.Read(func(s *v3.State) {
		if s.AccountBack("greptile", "o/r").Before(at) {
			t.Fatal("the writer did not journal the return")
		}
		seq = s.Seq
	})
	// Later answers move the fleet record on, not the moment of return.
	if _, err := f.store.Update(ctx, func(st *crq.State) error {
		st.NoteCoAnswerSeen(greptile, "o/other", 3, time.Now().UTC().Add(-time.Millisecond))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	follow()
	c.store.Read(func(s *v3.State) {
		if s.Seq != seq {
			t.Fatal("an ordinary answer was journaled as another return")
		}
	})
	if st, err := f.load(ctx); err != nil || func() bool { _, out := st.AccountOut(greptile, "o/r"); return out }() {
		t.Fatal("an old notice marked the account out again", err)
	}
}

func TestStandingRefusalStopsTheRound(t *testing.T) {
	c := newControl(nil)
	decision := func() v3.Decision {
		return v3.Decision{Action: "review", Reviewers: []v3.ReviewerStatus{
			{Name: "greptile", Selection: v3.Selection{Mode: "required"}, Status: "ready"},
			{Name: "codex", Selection: v3.Selection{Mode: "required"}, Status: "clean"},
		}}
	}
	c.noteDispatch("greptile", errors.New("reviewer is not enabled by the current fleet policy"), time.Now())
	d := decision()
	c.dispatchStatus(&d)
	if d.Action != "review" || d.Reviewers[0].Status != "not_asked" || !strings.Contains(d.Reviewers[0].Reason, "not enabled") {
		t.Fatalf("a fresh refusal must show, not block: %+v", d)
	}
	if d.RecheckAt == nil || time.Until(*d.RecheckAt) > refusalPatience {
		t.Fatalf("a waiting agent is not woken when the refusal starts to block: %+v", d.RecheckAt)
	}
	c.noteDispatch("greptile", errors.New("still refused"), time.Now())
	c.refused["greptile"] = refusal{since: time.Now().Add(-refusalPatience), err: "still refused"}
	d = decision()
	c.dispatchStatus(&d)
	if d.Action != "blocked" || !strings.Contains(d.Reason, "greptile cannot be asked: still refused") {
		t.Fatalf("a standing refusal kept the round waiting: %+v", d)
	}
	c.noteDispatch("greptile", nil, time.Now())
	d = decision()
	c.dispatchStatus(&d)
	if d.Action != "review" || d.Reviewers[0].Status != "ready" {
		t.Fatalf("a delivered request still reads refused: %+v", d)
	}
}

// Requirements the journal cannot take yet must not let a PR report done.
func TestUnappliedFleetRequirementsHoldDone(t *testing.T) {
	c := newControl(nil)
	done := func() v3.Decision {
		return v3.Decision{Pull: v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1}}, Action: "done"}
	}
	c.noteFollowed("o/r", errors.New("settle work receipt 3 on o/r#2 before changing policy"))
	d := done()
	c.dispatchStatus(&d)
	if d.Action != "wait" || d.RecheckAt == nil || !strings.Contains(d.Reason, "settle work receipt 3") {
		t.Fatalf("done under requirements the journal does not have yet: %+v", d)
	}
	c.noteFollowed("o/r", nil)
	d = done()
	c.dispatchStatus(&d)
	if d.Action != "done" {
		t.Fatalf("applied requirements still hold the PR: %+v", d)
	}
}
