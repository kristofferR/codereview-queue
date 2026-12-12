package serve

import (
	"fmt"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/state"
)

// The loader returns the same state on every read. This isolates the cost
// of refreshing an unchanged dashboard from the git and policy benchmarks.
func BenchmarkV2Dashboard(b *testing.B) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	st := state.New()
	st.Enrolled = make(map[string]state.RepoEnrollment)
	for i := range 150 {
		repo := fmt.Sprintf("example/service-%02d", i%50)
		st.Enrolled[repo] = state.RepoEnrollment{Enabled: true}
		at := now.Add(-time.Duration(i+1) * time.Minute)
		r := state.Round{
			Repo: repo, PR: i + 1, Head: fmt.Sprintf("%09x", i+1), Seq: int64(i + 1),
			Title: "Handle an interrupted request", EnqueuedAt: at, Phase: state.PhaseQueued,
		}
		if i >= 20 {
			r.Phase, r.FiredAt = state.PhaseCompleted, &at
			if i < 30 {
				r.Phase = state.PhaseReviewing
			}
		}
		st.PutRound(r)
	}
	opts := Options{
		Now: func() time.Time { return now }, MinInterval: 90 * time.Second, Inflight: 15 * time.Minute,
		Bots: []BotName{
			{Login: "reviewer[bot]", Name: "Reviewer", Primary: true, Required: true},
			{Login: "second[bot]", Name: "Second", Required: true},
		},
	}
	b.Run("Overview", func(b *testing.B) {
		srv := New(&stubLoader{st: st}, opts)
		bots := srv.botsFor(&st)
		for b.Loop() {
			_ = BuildOverview(st, now, opts.MinInterval, opts.Inflight, bots, 0, nil)
		}
	})
	for _, subscribers := range []int{0, 1} {
		b.Run(fmt.Sprintf("Refresh/%d-subscribers", subscribers), func(b *testing.B) {
			srv := New(&stubLoader{st: st}, opts)
			srv.refresh(b.Context())
			if subscribers == 1 {
				srv.subs[make(chan []byte, 1)] = struct{}{}
			}
			for b.Loop() {
				srv.refresh(b.Context())
			}
		})
	}
}
