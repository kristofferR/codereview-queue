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
