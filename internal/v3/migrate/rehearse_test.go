package migrate

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/state"
)

func TestRehearsalCarriesBothWritersObligations(t *testing.T) {
	at := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	reset := at.Add(time.Hour)
	v2 := state.New()
	v2.Rev = 11
	v2.Hold("o/r", 1, "private hold", "private author", at)
	v2.SetWorkClaim("o/r", 2, state.WorkClaim{Owner: "private worker", ExpiresAt: reset})
	v2.PutRound(state.Round{Repo: "o/r", PR: 2, Seq: -1, Head: "aaaaaaa", Phase: state.PhaseAwaitingRetry, RetryAt: &reset})
	v2.Account.BlockedUntil = &reset
	v2.Account.Fires = []time.Time{at}
	limit := 30
	v2.Fleet.WeeklyLimit = &limit
	export, err := json.Marshal(v2)
	if err != nil {
		t.Fatal(err)
	}
	const trace = `{"at":"2026-12-11T01:00:00Z","policy":{"reviewers":{"test":{"model":"local","estimate_cents":5,"interval":"10m"}},"rules":[{"id":"campaign","budget_cents":20,"reviewers":{"test":{"mode":"required"}}}]}}
{"at":"2026-12-11T01:01:00Z","pull":{"repo":"o/r","pr":3,"head":"old"}}
{"at":"2026-12-11T01:02:00Z","request":{"repo":"o/r","pr":3,"head":"old","reviewer":"test"}}
{"at":"2026-12-11T01:03:00Z","pull":{"repo":"o/r","pr":3,"head":"new"}}
{"at":"2026-12-11T01:04:00Z","hold":{"repo":"o/r","pr":3,"head":"new","reason":"private note"}}
{"at":"2026-12-11T01:05:00Z","pull":{"repo":"o/r","pr":4,"head":"fix","merge":"fix"}}
{"at":"2026-12-11T01:06:00Z","review":{"repo":"o/r","pr":4,"head":"fix","reviewer":"test","result":"clean"}}
{"at":"2026-12-11T01:07:00Z","work":{"repo":"o/r","pr":4,"head":"fix","action":"claim","host":"private-host","runner":"manual"}}
{"at":"2026-12-11T01:10:00Z","tick":true}`
	r, err := Rehearse(export, baseline(), "", strings.NewReader(trace))
	if err != nil {
		t.Fatal(err)
	}
	g := r.Rollback
	if r.ExportSHA256 != fmt.Sprintf("%x", sha256.Sum256(export)) || r.JournalSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(trace))) ||
		r.Sequence != 9 || r.Frozen.Revision != 11 || r.Frozen.Queue["o/r#2"].Sequence != -1 || r.Frozen.WeeklyFires != 1 ||
		r.Frozen.WeeklyLimit == nil || *r.Frozen.WeeklyLimit != 30 || len(g.Pending) != 1 || g.Pending[0].Head != "old" ||
		!slices.Equal(g.Held, []string{"o/r#1", "o/r#3"}) || !slices.Equal(g.Claimed, []string{"o/r#2", "o/r#4"}) ||
		g.Fixes["o/r#4"] != 8 || g.Spent["campaign"] != 5 || g.Limits["campaign"] != 20 ||
		!g.Windows["v2/metered"].Equal(reset) || !g.Windows["v3/test"].Equal(at.Add(12*time.Minute)) {
		t.Fatalf("lost a rollback guard: %+v", r)
	}
	if b, err := json.Marshal(r); err != nil || strings.Contains(string(b), "private") {
		t.Fatal("private operator details in report")
	}
	if _, err := Rehearse(export, baseline(), "", strings.NewReader(trace+"\n{")); err == nil {
		t.Fatal("accepted truncated journal")
	}
}
