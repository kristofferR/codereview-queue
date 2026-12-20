package crq

import (
	"strings"
	"testing"
	"time"
)

// SelfHQ before its cutover: Codex and Greptile required, CodeRabbit off.
func accountsConfig(t *testing.T, st *State, repo string, ov RepoReviewers) Config {
	t.Helper()
	cfg, err := BuildConfig(map[string]string{"CRQ_REPOS": repo})
	if err != nil {
		t.Fatal(err)
	}
	ov.PrimaryOff, ov.SetRequired, ov.SetCoBots = true, true, true
	if ov.Required == nil {
		ov.Required = []string{"chatgpt-codex-connector[bot]", "greptile-apps[bot]"}
	}
	ov.CoBots = []string{"chatgpt-codex-connector[bot]", "greptile-apps[bot]"}
	st.SetRepoOverride(repo, ov)
	return NewService(cfg, nil, NewMemoryStore(cfg), nil).ConfigIn(*st, repo)
}

func TestOutAccountIsWaivedExceptWhereItMustGate(t *testing.T) {
	const repo = "kristofferr/selfhq"
	notice := time.Date(2026, 12, 16, 15, 0, 22, 0, time.UTC)
	st := State{}
	st.NoteCoUnable("greptile-apps[bot]", repo, 1890, notice)

	cfg := accountsConfig(t, &st, repo, RepoReviewers{})
	if w := cfg.Waived(); len(w) != 1 || !sameBot(w[0], "greptile-apps[bot]") {
		t.Fatalf("waived = %v, want greptile", w)
	}
	p := cfg.policy()
	if containsBot(p.RequiredBots, "greptile-apps[bot]") || len(p.Waived) != 1 || !p.CoReviewers[1].Out {
		t.Fatalf("policy still gates on or triggers an out account: %+v", p)
	}
	blocked := accountsConfig(t, &st, repo, RepoReviewers{BlockWhenOut: []string{"greptile-apps[bot]"}})
	if len(blocked.Waived()) != 0 || !containsBot(blocked.policy().RequiredBots, "greptile-apps[bot]") {
		t.Fatal("a repository that blocks while the account is out waived it")
	}
	if why := outPending(blocked, repo, []string{"greptile-apps[bot]"}); !strings.Contains(why, "this repository waits for it") ||
		!strings.Contains(why, "crq reviewers restore greptile --account kristofferr") {
		t.Fatalf("blocked reason = %q", why)
	}

	last := accountsConfig(t, &st, repo, RepoReviewers{Required: []string{"greptile-apps[bot]"}})
	if len(last.Waived()) != 0 {
		t.Fatal("the last required reviewer was waived")
	}
	if why := outPending(last, repo, []string{"greptile-apps[bot]"}); !strings.Contains(why, "no other required reviewer can review") {
		t.Fatalf("last-gate reason = %q", why)
	}

	// A person restores it; rereading the original notice does not undo that.
	decided := accountsConfig(t, &st, repo, RepoReviewers{})
	if !st.RestoreAccount("greptile-apps", "kristofferr", "omarchy", notice.Add(time.Hour)) ||
		st.NoteCoUnable("greptile-apps[bot]", repo, 1890, notice) {
		t.Fatal("restore did not stick")
	}
	if cfg := accountsConfig(t, &st, repo, RepoReviewers{}); len(cfg.Waived()) != 0 || reviewersChanged(&st, repo, cfg) {
		t.Fatal("a restored account is still waived")
	}
	// A write decided while it was waived must not commit after the restore.
	if !reviewersChanged(&st, repo, decided) {
		t.Fatal("a decision made under the waiver survived the restore")
	}
}

// A round that completed without a reviewer whose account was out goes back
// in the queue once the account is back, and asks that reviewer once.
func TestRestoredAccountReopensWaivedRound(t *testing.T) {
	const repo = "kristofferr/selfhq"
	notice := time.Date(2026, 12, 16, 15, 0, 22, 0, time.UTC)
	st := State{}
	st.NoteCoUnable("greptile-apps[bot]", repo, 1890, notice)
	cfg := accountsConfig(t, &st, repo, RepoReviewers{})
	done := Round{Repo: repo, PR: 1892, Head: "abc1234", Phase: PhaseCompleted, Waived: cfg.Waived()}
	st.PutRound(done)
	if r := st.Round(repo, 1892); requeueIfReviewersChanged(&st, r) {
		t.Fatal("a round reopened while its waived reviewer is still out")
	}
	st.RestoreAccount("greptile-apps", "kristofferr", "omarchy", notice.Add(time.Hour))
	r := st.Round(repo, 1892)
	if !requeueIfReviewersChanged(&st, r) {
		t.Fatal("a round completed under a lifted waiver was not reopened")
	}
	if r = st.Round(repo, 1892); r.Phase != PhaseQueued || len(r.Waived) != 0 || !containsBot(r.ForceCoReviewers, "greptile-apps[bot]") {
		t.Fatalf("reopened round = %+v", r)
	}
}

// Accounts follow the newest answer whatever order the PRs are read in, and
// a block-only override is a real override.
func TestAnswerBeforeOlderNotice(t *testing.T) {
	const repo = "kristofferr/selfhq"
	notice := time.Date(2026, 12, 16, 15, 0, 22, 0, time.UTC)
	st := State{}
	if !st.NoteCoAnswerSeen("greptile-apps[bot]", repo, notice.Add(time.Hour)) {
		t.Fatal("an answer with no notice on record was dropped")
	}
	st.NoteCoUnable("greptile-apps[bot]", "kristofferr/other", 7, notice)
	if _, out := st.AccountOut("greptile-apps[bot]", repo); out {
		t.Fatal("an older notice read later marked a working account out")
	}
	if repoOverrideEmpty(RepoReviewers{BlockWhenOut: []string{"greptile-apps[bot]"}}) {
		t.Fatal("an override that only blocks while an account is out counts as empty")
	}
}

// The dashboard changes one reviewer's choice at a time, so it can never
// drop a choice it was not shown.
func TestBlockWhenOutChangesOneReviewer(t *testing.T) {
	const repo = "kristofferr/selfhq"
	cfg, err := BuildConfig(map[string]string{"CRQ_REPOS": repo})
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(cfg, nil, NewMemoryStore(cfg), nil)
	ctx := t.Context()
	if _, err := s.SetBlockWhenOut(ctx, repo, []string{"greptile"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockWhenOut(ctx, repo, "macroscope", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockWhenOut(ctx, repo, "greptile", false); err != nil {
		t.Fatal(err)
	}
	st, _, err := s.store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ov, _ := st.RepoOverride(repo); len(ov.BlockWhenOut) != 1 || !sameBot(ov.BlockWhenOut[0], "macroscopeapp[bot]") {
		t.Fatalf("block when out = %v, want macroscope alone", ov.BlockWhenOut)
	}
}
