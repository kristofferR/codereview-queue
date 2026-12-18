package state

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

// Include the per-PR indexes, legacy mirrors and archive that a bare map
// of queued rounds would miss. Build them through the production methods.
func benchmarkFleet(now time.Time, repos, rounds int) State {
	st := New()
	st.Enrolled = make(map[string]RepoEnrollment)
	for i := range rounds + ArchiveMax {
		// Entries after the current rounds are older heads of the same PRs.
		pull := i % rounds
		repo := fmt.Sprintf("example/service-%02d", pull%repos)
		st.Enrolled[repo] = RepoEnrollment{Enabled: true, By: "operator", UpdatedAt: &now}
		at := now.Add(-time.Duration(i+10) * time.Minute)
		r := Round{
			Repo: repo, PR: pull + 1, Head: fmt.Sprintf("%09x", i+1), Seq: int64(rounds + ArchiveMax - i),
			Title: "Handle an interrupted request", EnqueuedAt: at, Phase: PhaseCompleted,
		}
		if i < 10 {
			r.Phase = PhaseQueued
		} else {
			fired, answered := at.Add(time.Minute), at.Add(3*time.Minute)
			r.FiredAt, r.PrimaryAnsweredAt, r.CommandID = &fired, &answered, 10*r.Seq
			r.RecordPosted("reviewer[bot]", r.CommandID, fired)
			for j, login := range []string{codexCoBotKey, "cursor", "macroscopeapp"} {
				id := r.CommandID + int64(j+1)
				r.SetCoCommand(login, id, fired)
				r.NoteCoAnswer(login, answered)
				r.RecordPosted(login, id, fired)
			}
			st.NoteReviewedHead(repo, r.PR, r.Head)
		}
		if i < rounds {
			st.PutRound(r)
		} else {
			r.Phase = PhaseAbandoned
			st.Archive = append(st.Archive, r)
		}
	}
	st.NextSeq = int64(rounds + ArchiveMax + 1)
	st.Normalize(now)
	return st
}

func BenchmarkV2State(b *testing.B) {
	b.Setenv(gitFallbackEnv, "")
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cfg := StoreConfig{GateRepo: "example/state", StateRef: "test", Host: "worker"}
	for _, size := range []struct{ repos, rounds int }{{30, 60}, {80, 250}} {
		b.Run(fmt.Sprintf("%d-rounds", size.rounds), func(b *testing.B) {
			st := benchmarkFleet(now, size.repos, size.rounds)
			raw, err := json.MarshalIndent(st, "", "  ")
			if err != nil {
				b.Fatal(err)
			}
			b.Run("Decode", func(b *testing.B) {
				store := NewGitStateStore(cfg, nil, nil)
				b.SetBytes(int64(len(raw)))
				for b.Loop() {
					if _, _, err := store.decodeState(raw, Revision{}); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("Clone", func(b *testing.B) {
				for b.Loop() {
					_ = Clone(st)
				}
			})
			b.Run("Normalize", func(b *testing.B) {
				for b.Loop() {
					st.Normalize(now)
				}
			})
			b.Run("Encode", func(b *testing.B) {
				b.SetBytes(int64(len(raw)))
				for b.Loop() {
					if _, err := json.MarshalIndent(st, "", "  "); err != nil {
						b.Fatal(err)
					}
				}
			})
			warmStore := func(b *testing.B) *GitStateStore {
				b.Helper()
				remote := httptest.NewServer(newGitData())
				b.Cleanup(remote.Close)
				store := NewGitStateStore(cfg, gh.NewTestClient(remote.URL, remote.Client()), nil)
				b.Cleanup(func() { store.Close() })
				if _, err := store.Update(b.Context(), func(s *State) error {
					*s = Clone(st)
					return nil
				}); err != nil {
					b.Fatal(err)
				}
				if _, _, err := store.Load(b.Context()); err != nil {
					b.Fatal(err)
				}
				return store
			}
			b.Run("WarmLoad", func(b *testing.B) {
				store := warmStore(b)
				for b.Loop() {
					if _, _, err := store.Load(b.Context()); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("Update", func(b *testing.B) {
				store := warmStore(b)
				var n int
				for b.Loop() {
					n++
					if _, err := store.Update(b.Context(), setWarn(strconv.Itoa(n))); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
