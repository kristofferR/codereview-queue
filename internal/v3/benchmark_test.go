package v3

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// Match the baseline population sizes. Queries act on the writer's
// projection. Only the cold path reads JSONL.
func benchmarkTrace(b *testing.B, repos, jobs int, version uint8) []byte {
	b.Helper()
	var log bytes.Buffer
	enc := json.NewEncoder(&log)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	record := func(e Event) {
		now = now.Add(time.Second)
		e.At = now
		e.Version = version
		if err := enc.Encode(e); err != nil {
			b.Fatal(err)
		}
	}
	p := Policy{Reviewers: map[string]Reviewer{}, Rules: []Rule{{ID: "all", Reviewers: map[string]Selection{}}}}
	names := []string{"first", "second", "third", "fourth"}
	for _, n := range names {
		p.Reviewers[n] = Reviewer{Model: n}
		p.Rules[0].Reviewers[n] = Selection{Mode: "required"}
	}
	record(Event{Policy: &p})
	for i := jobs + 49; i >= 0; i-- {
		num := i % jobs
		pull := Pull{Target: Target{Repo: fmt.Sprintf("example/service-%02d", num%repos), PR: num + 1, Head: fmt.Sprintf("%09x", i+1)}, Title: "Handle an interrupted request", Merge: "ready"}
		event := Event{Pull: &pull, Snapshot: true}
		if i >= 10 {
			for _, name := range names {
				event.Reviews = append(event.Reviews, Review{Request: Request{Target: pull.Target, Reviewer: name}, Result: "clean", Observed: now, Body: "Complete"})
			}
		}
		record(event)
	}
	return log.Bytes()
}

func BenchmarkV3(b *testing.B) {
	for _, size := range []struct{ repos, jobs int }{{30, 60}, {80, 250}} {
		b.Run(fmt.Sprintf("%d-jobs", size.jobs), func(b *testing.B) {
			data := benchmarkTrace(b, size.repos, size.jobs, JournalVersion)
			s, err := Replay(bytes.NewReader(data))
			if err != nil {
				b.Fatal(err)
			}
			b.Run("Why", func(b *testing.B) {
				for b.Loop() {
					if d, err := s.Why("example/service-15", 16, s.Now); err != nil || d.Action != "done" {
						b.Fatal(d, err)
					}
				}
			})
			b.Run("Next", func(b *testing.B) {
				for b.Loop() {
					if n := s.Next("first", s.Now); n == nil || n.PR != 10 {
						b.Fatal(n)
					}
				}
			})
			b.Run("Decisions", func(b *testing.B) {
				for b.Loop() {
					_ = s.Decisions(s.Now)
				}
			})
			recoverTrace := func(b *testing.B, data []byte) {
				b.SetBytes(int64(len(data)))
				for b.Loop() {
					if _, err := Replay(bytes.NewReader(data)); err != nil {
						b.Fatal(err)
					}
				}
			}
			b.Run("Recovery", func(b *testing.B) { recoverTrace(b, data) })
			b.Run("RecoveryLegacy", func(b *testing.B) {
				recoverTrace(b, benchmarkTrace(b, size.repos, size.jobs, 0))
			})
		})
	}
}
