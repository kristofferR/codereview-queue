package dispatch

import (
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Dispatch must reach the same answer with an old request on GitHub and with
// only the writer's memory of it.
func TestDeletedRequestStillCounts(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(j *Job, old *v3.Command)
		want string
	}{
		"once per PR, asked on an older head": {func(j *Job, old *v3.Command) { j.Once, old.Head = true, strings.Repeat("c", 40) }, Blocked},
		"already asked on this head":          {func(*Job, *v3.Command) {}, Blocked},
		"asked before the retry cutoff":       {func(j *Job, old *v3.Command) { j.After = old.Outcome.CreatedAt }, Posted},
		"asked before the account came back":  {func(j *Job, old *v3.Command) { j.AccountBack = old.Outcome.CreatedAt }, Posted},
		"asked by another account":            {func(_ *Job, old *v3.Command) { old.Outcome.Actor = "previous" }, Blocked},
		"asked on an older head":              {func(_ *Job, old *v3.Command) { old.Head = strings.Repeat("c", 40) }, Posted},
	} {
		t.Run(name, func(t *testing.T) {
			var results []Result
			for _, deleted := range []bool{false, true} {
				j, f := fixture("codex")
				at := j.StartedAt.Add(time.Minute)
				old := v3.Command{Receipt: j.Receipt, ReservedAt: j.StartedAt,
					Outcome: &v3.Delivery{Handoff: j.Handoff, Status: Posted, CommentID: 501, Actor: "operator", CreatedAt: at}}
				j.Handoff, j.ReservedAt = 24, at.Add(10*time.Minute)
				j.Spent = func(id int64) bool { return id == 501 }
				tc.edit(&j, &old)
				if deleted {
					j.Removed = []v3.Command{old}
				} else {
					body, ok := RequestBody(old)
					if !ok {
						t.Fatal("no text for a posted request")
					}
					c := comment(body, at)
					c["fullDatabaseId"] = "501"
					if old.Outcome.Actor != "operator" {
						c["author"], c["viewerDidAuthor"] = data{"login": old.Outcome.Actor, "__typename": "User"}, false
					}
					f.pull["comments"] = page(c)
				}
				r, err := Execute(t.Context(), f, j, allow)
				if err != nil || r.Status != tc.want || (tc.want == Posted) != (f.sends == 1) {
					t.Fatalf("deleted %t: %+v, %v, sends %d", deleted, r, err, f.sends)
				}
				r.CreatedAt = time.Time{}
				results = append(results, r)
			}
			if results[0] != results[1] {
				t.Fatalf("deleting the comment changed the answer: %+v", results)
			}
		})
	}
}
