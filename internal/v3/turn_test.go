package v3

import (
	"cmp"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// Every reason in the dashboard's contract, with what leads to it. Codex is
// required with a limit of 30 minutes. Rabbit has one slot and an allowance.
func TestWhoseTurn(t *testing.T) {
	const minute = time.Minute
	head2 := strings.Repeat("c", 40)
	review := func(p Pull, name, result string, more ...Finding) Review {
		return Review{Request: Request{p.Target, name}, Result: result, Observed: base.Add(5 * time.Second), Findings: more}
	}
	bug := func(p Pull) Finding { return Finding{ID: "one", Title: "bug", Head: p.Head} }
	see := func(p Pull, reviews ...Review) Event { return Event{Pull: &p, Snapshot: true, Reviews: reviews} }
	gated := func(p Pull, merge, reason string) Event {
		p.Merge, p.Reason = merge, reason
		return see(p, review(p, "codex", "clean"))
	}
	need := func(name string, sel Selection) Event {
		return set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{name: sel}})
	}
	merge := Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Merge: new("squash")}}}
	ask := func(j *journal, p Pull, name string) {
		j.record(Event{Reserve: &Request{p.Target, name}})
		j.record(Event{Delivery: &Delivery{Status: "posted", Handoff: j.s.Seq, CommentID: int64(j.s.Seq), CreatedAt: j.s.Now.Add(time.Second), Actor: "operator"}})
	}
	claim := func(j *journal, p Pull, runner string) uint64 {
		w := WorkEvent{Target: p.Target, Action: "claim", Host: "desk", Runner: runner}
		if runner == "manual" {
			w.Host, w.Machine, w.Agent = "agent-1", "desk", "Claude"
			w.Lease, w.FixBase = Duration(ManualLease), p.Head
		}
		j.record(Event{Work: &w})
		return j.s.Seq
	}
	work := func(j *journal, p Pull, receipt uint64, action, commit string) {
		clean := false
		w := WorkEvent{Target: p.Target, Action: action, Host: j.s.Jobs[p.Key()].Work.Host, Receipt: receipt, Commit: commit}
		if commit != "" {
			w.Dirty = &clean
		}
		j.record(Event{Work: &w})
	}
	launched := func(j *journal, p Pull) uint64 {
		r := claim(j, p, "t3")
		j.record(Event{Work: &WorkEvent{Target: p.Target, Action: "start", Host: "desk", Receipt: r, ProjectID: "project"}},
			Event{Work: &WorkEvent{Target: p.Target, Action: "bind", Host: "desk", Receipt: r, ThreadID: "thread"}})
		return r
	}
	// p becomes the lowest of n layers. The others are #2 and up.
	stack := func(p Pull, n int) []Pull {
		p.Stack, p.StackBase = "4", "main"
		layers := []Pull{p}
		for i := 1; i < n; i++ {
			next, below := p, layers[i-1]
			next.PR, next.Head = i+1, strings.Repeat(string("0123456789"[i]), 40)
			next.Branch, next.BaseBranch, next.BaseHead = "layer"+next.Head[:1], below.Branch, below.Head
			layers = append(layers, next)
		}
		return layers
	}
	type scene struct {
		name, turn, code, reason string
		since                    time.Duration // after base, -1 for unknown
		at                       time.Duration // when it is asked, after base
		play                     func(*journal, Pull)
		live                     func(*Decision) // what only a running writer knows
		waitsFor                 string
		pr                       int // when it is not about #1
	}
	scenes := []scene{
		{name: "ready", turn: "you", code: "ready_to_merge", reason: "Ready to merge. Codex found nothing.", since: 5 * time.Second,
			play: func(j *journal, p Pull) { j.record(see(p, review(p, "codex", "clean"))) }},
		{name: "ready again after GitHub looked once more", turn: "you", code: "ready_to_merge", reason: "Ready to merge. Codex found nothing.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(gated(p, "ready", ""), gated(p, "wait", "not confirmed"), gated(p, "ready", ""))
			}},
		{name: "settled", turn: "you", code: "ready_to_merge", reason: "Ready to merge. What Codex found is settled.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				once := true
				j.record(set(Rule{ID: "once", Scope: Scope{Repo: "o/r"}, OnePass: &once}))
				p.Threads = map[string]bool{"thread:one": true}
				j.record(see(p, review(p, "codex", "findings", Finding{ID: "thread:one", Title: "bug"})))
			}},
		{name: "ready without one", turn: "you", code: "ready_to_merge", reason: "Ready to merge. Codex found nothing. crq went on without Cubic.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(need("cubic", gate), Event{Outage: &Outage{Reviewer: "cubic", Owner: "o", Since: base, Means: "usage limit"}}, see(p, review(p, "codex", "clean")))
			}},
		{name: "ready in a stack", turn: "you", code: "ready_to_merge", since: 5 * time.Second,
			reason: "Ready to merge. Codex found nothing. crq leaves it to you: part of a stack, merge the whole stack with gh stack merge.",
			play: func(j *journal, p Pull) {
				p.Stack, p.StackBase = "4", "main"
				j.record(merge, see(p, review(p, "codex", "clean")))
			}},
		{name: "held", turn: "you", code: "on_hold", reason: "On hold: waiting for the design.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(Event{Hold: &Hold{Target: p.Target, Reason: "waiting for the design"}})
			}},
		{name: "nobody required", turn: "you", code: "no_reviewer", reason: "No required reviewer is set for it.", since: 4 * time.Second,
			play: func(j *journal, p Pull) { j.record(need("codex", Selection{Mode: "optional"})) }},
		{name: "late", turn: "you", code: "reviewer_late", reason: "Codex did not answer within its limit.", at: 40 * minute, since: 30*minute + 4*time.Second,
			play: func(*journal, Pull) {}},
		{name: "silent", turn: "you", code: "reviewer_silent", reason: "Codex has not reacted to two requests.", since: 6 * time.Second,
			play: func(j *journal, p Pull) { ask(j, p, "codex") },
			live: func(d *Decision) { d.Action, d.Blame.Reviewer, d.Reviewers[0].Status = "blocked", "codex", "stalled" }},
		{name: "its account is out", turn: "you", code: "reviewer_unavailable", reason: "Codex is required, and its account is out: usage limit.", since: 0,
			play: func(j *journal, p Pull) {
				j.record(Event{Outage: &Outage{Reviewer: "codex", Owner: "o", Since: base, Means: "usage limit"}})
			}},
		{name: "cannot review", turn: "you", code: "reviewer_unavailable", reason: "Codex cannot review this commit.", since: 5 * time.Second,
			play: func(j *journal, p Pull) { j.record(see(p, review(p, "codex", "unavailable"))) }},
		{name: "refused", turn: "you", code: "reviewer_refused", reason: "crq cannot ask Codex. Run crq why to see what stops it.", since: -1,
			play: func(*journal, Pull) {},
			live: func(d *Decision) {
				d.Action, d.Blame.Reviewer, d.Reviewers[0].Status, d.Reviewers[0].Reason = "blocked", "codex", "not_asked", "not asked: GitHub said no"
			}},
		{name: "every round used", turn: "you", code: "review_limit", reason: "It has used its 1 review round.", since: 7 * time.Second,
			play: func(j *journal, p Pull) {
				one := 1
				j.record(set(Rule{ID: "one", Scope: Scope{Repo: "o/r"}, MaxReviewRounds: &one}), see(p, review(p, "codex", "clean")))
				p.Head = head2
				j.record(see(p))
			}},
		{name: "no budget left", turn: "you", code: "review_limit", reason: "Its budget does not allow Codex.", since: 4 * time.Second,
			play: func(j *journal, p Pull) {
				none := int64(0)
				j.record(set(Rule{ID: "free", Scope: Scope{Repo: "o/r"}, BudgetCents: &none}))
			}},
		{name: "one is late, but another cannot be paid", turn: "you", code: "review_limit", reason: "Its budget does not allow Cubic.", at: 40 * minute, since: 4 * time.Second,
			play: func(j *journal, p Pull) {
				none, long := int64(0), Duration(10*time.Hour)
				j.record(need("cubic", gate), set(Rule{ID: "free", Scope: Scope{Repo: "o/r"}, BudgetCents: &none, Deadline: &long, DeadlineFor: "cubic"}), see(p))
			}},
		{name: "nobody answered, and GitHub blocks it too", turn: "you", code: "reviewer_unavailable", reason: "No required reviewer could review it.", at: 40 * minute, since: -1,
			play: func(j *journal, p Pull) {
				window := Duration(30 * minute)
				j.record(need("cubic", gate), set(Rule{ID: "skip", Scope: Scope{Repo: "o/r"}, Deadline: &window, OnTimeout: TimeoutSkip}),
					Event{Outage: &Outage{Reviewer: "cubic", Owner: "o", Since: base, Means: "usage limit"}})
				p.Merge, p.Reason = "blocked", "branch protection"
				j.record(see(p))
			}},
		{name: "an account is out, and another reviewer refused", turn: "you", code: "reviewer_unavailable", reason: "Cubic is required, and its account is out: usage limit.", since: 0,
			play: func(j *journal, p Pull) {
				j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": {Mode: "required"}, "cubic": {Mode: "required", IfOut: "block"}}}), Event{Outage: &Outage{Reviewer: "cubic", Owner: "o", Since: base, Means: "usage limit"}},
					see(p, review(p, "codex", "unavailable")))
			}},
		{name: "the stage before never cleared", turn: "you", code: "reviewer_late", reason: "Codex did not answer within its limit.", at: 40 * minute, since: 30*minute + 4*time.Second,
			play: func(j *journal, p Pull) {
				j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": {Mode: "required"}, "cubic": {Mode: "required", MustAnswer: true, Stage: 1}}}))
			}},
		{name: "nobody required, and the optional one is out", turn: "you", code: "no_reviewer", reason: "No required reviewer is set for it.", since: 4 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(need("codex", Selection{Mode: "optional"}), Event{Outage: &Outage{Reviewer: "codex", Owner: "o", Since: base, Means: "usage limit"}})
			}},
		{name: "ready once the limit let it", turn: "you", code: "ready_to_merge", reason: "Ready to merge. Codex found nothing. crq went on without Cubic.", at: 40 * minute, since: 30*minute + 4*time.Second,
			play: func(j *journal, p Pull) {
				window := Duration(30 * minute)
				j.record(need("cubic", gate), set(Rule{ID: "skip", Scope: Scope{Repo: "o/r"}, Deadline: &window, DeadlineFor: "cubic", OnTimeout: TimeoutSkip}), see(p, review(p, "codex", "clean")))
			}},
		{name: "one must answer and cannot, another's account is out", turn: "you", code: "reviewer_unavailable", reason: "Cubic cannot review this commit.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"codex": {Mode: "required", MustAnswer: true, IfOut: "block"}, "cubic": gate}}),
					Event{Outage: &Outage{Reviewer: "codex", Owner: "o", Since: base, Means: "usage limit"}}, see(p, review(p, "cubic", "unavailable")))
			}},
		{name: "the money ran out in the last round", turn: "you", code: "review_limit", reason: "Its budget does not allow Cubic.", since: 4 * time.Second,
			play: func(j *journal, p Pull) {
				one, none := 1, int64(0)
				j.record(need("cubic", gate), see(p, review(p, "codex", "clean")), set(Rule{ID: "one", Scope: Scope{Repo: "o/r"}, MaxReviewRounds: &one, BudgetCents: &none}))
			}},
		{name: "cancelled", turn: "you", code: "round_cancelled", reason: "The review round of this commit was cancelled.", since: 7 * time.Second,
			play: func(j *journal, p Pull) {
				j.ask(p, "codex")
				j.record(cancelOf(p))
			}},
		{name: "disputed", turn: "you", code: "disputed_findings", reason: "The same findings were dismissed twice.", since: -1,
			play: func(j *journal, p Pull) {
				j.record(see(p, review(p, "codex", "findings", bug(p))))
				j.s.Jobs[p.Key()].Rounds[p.Head].repeatedDismissal = true
				j.record(Event{Resolve: &Resolution{p.Target, "one", "no"}})
			}},
		{name: "changes requested", turn: "you", code: "changes_requested", reason: "Somebody requested changes on GitHub.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(gated(p, "blocked", "changes requested by a"))
			}},
		{name: "open thread", turn: "you", code: "open_threads", reason: "Somebody's review thread on GitHub is still open.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(gated(p, "blocked", "1 unresolved review thread(s) from people: https://github.com/o/r/pull/1#x"))
			}},
		{name: "check to approve", turn: "you", code: "check_needs_approval", reason: "deploy waits for someone to approve it.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(gated(p, "blocked", "deploy waits for someone to approve it"))
			}},
		{name: "protected", turn: "you", code: "merge_blocked", reason: "GitHub does not allow the merge yet. Look at its approvals and branch rules.", since: 5 * time.Second,
			play: func(j *journal, p Pull) { j.record(gated(p, "blocked", "branch protection")) }},
		{name: "question", turn: "you", code: "agent_question", reason: "crq's fixer on desk asked a question.", since: 10 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(true)}}}, see(p, review(p, "codex", "findings", bug(p))))
				work(j, p, launched(j, p), "question", "")
			}},
		{name: "its process is still there", turn: "you", code: "agent_stuck", reason: "crq's fixer on desk is done, but a process still uses its checkout.", since: 10 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(true)}}}, see(p, review(p, "codex", "findings", bug(p))))
				work(j, p, launched(j, p), "draining", "")
			}},
		{name: "asked to stop", turn: "you", code: "agent_stuck", reason: "Somebody asked for crq's fixer on desk to stop. Check that it has.", since: 9 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(true)}}}, see(p, review(p, "codex", "findings", bug(p))))
				work(j, p, launched(j, p), "cancel", "")
			}},
		{name: "its thread failed", turn: "you", code: "agent_stuck", reason: "crq's fixer on desk failed. T3 may resume it, or you settle it there.", since: 10 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(true)}}}, see(p, review(p, "codex", "findings", bug(p))))
				work(j, p, launched(j, p), "recovery", "")
			}},

		{name: "findings", turn: "nobody", code: "findings", reason: "1 open finding from Codex.", since: 5 * time.Second,
			play: func(j *journal, p Pull) { j.record(see(p, review(p, "codex", "findings", bug(p)))) }},
		{name: "an older finding is still open", turn: "nobody", code: "findings", reason: "1 open finding.", since: 6 * time.Second,
			play: func(j *journal, p Pull) {
				old := Review{Request: Request{p.Target, "codex"}, Unbound: true, Result: "findings", Observed: base.Add(5 * time.Second), Findings: []Finding{{ID: "thread:one", Title: "bug"}}}
				p.Threads = map[string]bool{"thread:one": false}
				j.record(see(p, old))
				p.Head = head2
				old.Target = p.Target
				j.record(see(p, old))
			}},
		{name: "given back", turn: "nobody", code: "findings", reason: "1 open finding from Codex.", since: 8 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(see(p, review(p, "codex", "findings", bug(p))))
				r := claim(j, p, "manual")
				work(j, p, r, "canceled", "")
				j.record(Event{Work: &WorkEvent{Target: p.Target, Action: "ack", Host: "agent-1", Receipt: r, Reason: "gave up"}})
			}},
		{name: "conflict", turn: "nobody", code: "conflict", reason: "It conflicts with main.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				p.Conflict = true
				j.record(gated(p, "fix", "merge conflict"))
			}},
		{name: "failed check", turn: "nobody", code: "check_failed", reason: "build and test failed.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				p.Checks = []Check{{Name: "build", State: "fail"}, {Name: "test", State: "fail"}}
				j.record(gated(p, "fix", "CI failed: build"))
			}},
		{name: "failed, as older records say it", turn: "nobody", code: "check_failed", reason: "CI failed: build.", since: 5 * time.Second,
			play: func(j *journal, p Pull) { j.record(gated(p, "fix", "CI failed: build")) }},
		{name: "behind", turn: "nobody", code: "behind", reason: "It is behind main.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				p.Behind = true
				j.record(gated(p, "fix", "branch is behind its base"))
			}},
		{name: "the agent went away", turn: "nobody", code: "agent_lost", reason: "Claude on desk stopped reporting before it was done.", at: 3 * time.Hour, since: 2*time.Hour + 6*time.Second,
			play: func(j *journal, p Pull) {
				j.record(see(p, review(p, "codex", "findings", bug(p))))
				claim(j, p, "manual")
			}},
		{name: "nobody settled the result", turn: "nobody", code: "agent_lost", reason: "Claude on desk stopped, and nobody has checked what it left behind.", at: 3 * time.Hour, since: 7 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(see(p, review(p, "codex", "findings", bug(p))))
				work(j, p, claim(j, p, "manual"), "finished", head2)
			}},

		{name: "fixing", turn: "agent", code: "agent_fixing", reason: "Claude on desk is fixing 1 finding.", since: 6 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(see(p, review(p, "codex", "findings", bug(p))))
				claim(j, p, "manual")
			}},
		{name: "pushed", turn: "agent", code: "agent_finishing", reason: "Claude on desk pushed its fix and has to finish.", since: 6 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(see(p, review(p, "codex", "findings", bug(p))))
				work(j, p, claim(j, p, "manual"), "finished", head2)
				p.Head = head2
				j.record(see(p))
			}},
		{name: "another layer is being fixed", turn: "agent", code: "stack_fix", reason: "Claude on desk works on o/r#2, in the same stack.", since: 7 * time.Second, waitsFor: "o/r#2",
			play: func(j *journal, p Pull) {
				l := stack(p, 2)
				j.record(see(l[0], review(l[0], "codex", "clean")), see(l[1], review(l[1], "codex", "findings", bug(l[1]))))
				claim(j, l[1], "manual")
			}},

		{name: "reviewing", turn: "reviewer", code: "reviewer_running", reason: "Codex is reviewing it.", since: 5 * time.Second,
			play: func(j *journal, p Pull) { j.record(see(p, review(p, "codex", "running"))) }},
		{name: "asked", turn: "reviewer", code: "reviewer_asked", reason: "Codex was asked and has not answered yet.", since: 6 * time.Second,
			play: func(j *journal, p Pull) { ask(j, p, "codex") }},
		{name: "only a model reviewer is left", turn: "you", code: "reviewer_to_start", since: 4 * time.Second,
			reason: "Local is a model reviewer, somebody has to run crq review local o/r 1 where crq serve runs.",
			play:   func(j *journal, p Pull) { j.record(need("local", gate), see(p, review(p, "codex", "clean"))) }},
		{name: "a model reviewer starts by hand, whoever else is reviewing", turn: "you", code: "reviewer_to_start", since: 4 * time.Second,
			reason: "Local is a model reviewer, somebody has to run crq review local o/r 1 where crq serve runs.",
			play:   func(j *journal, p Pull) { j.record(need("local", gate), see(p, review(p, "codex", "running"))) }},
		{name: "queued", turn: "reviewer", code: "reviewer_queued", reason: "Codex is asked when its turn comes.", since: 4 * time.Second,
			play: func(*journal, Pull) {}},
		{name: "no allowance", turn: "reviewer", code: "reviewer_limited", reason: "Rabbit has no allowance left for now.", since: 4 * time.Second,
			play: func(j *journal, p Pull) {
				until := base.Add(20 * minute)
				retry := review(p, "rabbit", "retry")
				retry.Unbound, retry.RetryAt = true, &until
				j.record(need("rabbit", gate), see(p, review(p, "codex", "running"), retry))
			}},
		{name: "never asked by crq", turn: "reviewer", code: "reviewer_awaited", reason: "Shy has not reviewed it, and crq does not ask it.", since: 4 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(Event{ReviewerEdit: &ReviewerEdit{Name: "shy", Set: Reviewer{Login: "shy[bot]"}}}, need("shy", gate), see(p, review(p, "codex", "clean")))
			}},
		{name: "an optional one is under way", turn: "reviewer", code: "reviewer_optional", reason: "Ready. crq merges it when the reviews that are under way are in, or after half an hour.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(merge, need("rabbit", Selection{Mode: "optional"}), see(p, review(p, "codex", "clean"), review(p, "rabbit", "running")))
			}},
		{name: "an optional one never holds up a person", turn: "you", code: "ready_to_merge", reason: "Ready to merge. Codex found nothing.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(need("rabbit", Selection{Mode: "optional"}), see(p, review(p, "codex", "clean"), review(p, "rabbit", "running")))
			}},

		{name: "checks", turn: "github", code: "checks_running", reason: "Waits for build on GitHub.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				p.Head, p.Checks = head2, []Check{{Name: "build", State: "pending"}}
				j.record(gated(p, "wait", "waiting for CI: build"))
			}},
		{name: "mergeability", turn: "github", code: "merge_check", reason: "GitHub works out whether it can be merged.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				p.Head = head2
				j.record(gated(p, "wait", "not confirmed"))
			}},
		{name: "a reviewer's own check", turn: "github", code: "checks_running", reason: "Waits for Codzee review to pass on GitHub, which is a reviewer's own check.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				p.Head = head2
				j.record(gated(p, "wait", ReviewerRed+"Codzee review"))
			}},
		{name: "checks run again", turn: "github", code: "checks_running", reason: "Waits for build on GitHub.", since: 6 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(gated(p, "ready", ""))
				p.Checks = []Check{{Name: "build", State: "pending"}}
				j.record(gated(p, "wait", "waiting for CI: build"), gated(p, "wait", "waiting for CI: build"))
			}},
		{name: "the lowest layer has a new commit", turn: "github", code: "reading", reason: "crq has to read its stack from GitHub again.", since: -1, pr: 3,
			play: func(j *journal, p Pull) {
				l := stack(p, 3)
				j.record(see(l[0]), see(l[1]), see(l[2]))
				l[0].Head = head2
				j.record(see(l[0]))
			}},
		{name: "nobody knows the layer below", turn: "github", code: "reading", reason: "crq has to read its stack from GitHub again.", since: -1,
			play: func(j *journal, p Pull) {
				p.Stack, p.StackBase, p.BaseBranch = "4", "main", "gone"
				j.record(see(p))
			}},
		{name: "a comment that may have arrived", turn: "github", code: "settling", reason: "crq checks whether its last comment reached GitHub.", since: -1, at: 2 * minute,
			play: func(j *journal, p Pull) { j.record(Event{Reserve: &Request{p.Target, "codex"}}) }},
		{name: "a comment on the commit before may have arrived", turn: "github", code: "settling", reason: "crq checks whether its last comment reached GitHub.", since: -1, at: 2 * minute,
			play: func(j *journal, p Pull) {
				j.record(Event{Reserve: &Request{p.Target, "codex"}})
				j.record(Event{Delivery: &Delivery{Status: "uncertain", Handoff: j.s.Seq, Reason: "no reply"}})
				p.Head = head2
				j.record(see(p))
			}},
		{name: "nobody knows what became of another reviewer's comment", turn: "github", code: "settling", reason: "crq checks whether its last comment reached GitHub.", since: -1, at: 2 * minute, pr: 2,
			play: func(j *journal, p Pull) {
				other := p
				other.PR, other.Head = 2, head2
				j.record(set(Rule{ID: "two", Scope: Scope{Repo: "o/r", PRs: []int{2}}, Reviewers: map[string]Selection{"codex": {Mode: "off"}, "cubic": gate}}),
					see(other), Event{Reserve: &Request{p.Target, "codex"}})
			}},
		{name: "a comment that is being sent", turn: "reviewer", code: "reviewer_queued", reason: "Codex is asked when its turn comes.", since: 4 * time.Second,
			play: func(j *journal, p Pull) { j.record(Event{Reserve: &Request{p.Target, "codex"}}) }},
		{name: "merging", turn: "github", code: "merging", reason: "crq asked GitHub to merge it and has no answer yet.", since: 7 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(merge, see(p, review(p, "codex", "clean")), Event{Merge: &Merge{Target: p.Target, Base: "main", Method: "squash"}})
			}},
		{name: "merged a moment ago", turn: "github", code: "merging", reason: "It is merged, and crq waits for GitHub to show that.", since: 7 * time.Second,
			play: func(j *journal, p Pull) {
				m := Merge{Target: p.Target, Base: "main", Method: "squash"}
				j.record(merge, see(p, review(p, "codex", "clean")), Event{Merge: &m})
				done := m
				done.Receipt, done.Status, done.Commit = j.s.Seq, MergeMerged, head2
				j.record(Event{Merge: &done}, Event{Hold: &Hold{Target: p.Target, Reason: "too late"}})
			}},
		{name: "merged, and seen in a stack that is being fixed", turn: "github", code: "merging", reason: "It is merged, and crq waits for GitHub to show that.", since: 7 * time.Second,
			play: func(j *journal, p Pull) {
				m := Merge{Target: p.Target, Base: "main", Method: "squash"}
				j.record(merge, see(p, review(p, "codex", "clean")), Event{Merge: &m})
				done := m
				done.Receipt, done.Status, done.Commit = j.s.Seq, MergeMerged, head2
				l := stack(p, 2)
				l[1].Head = strings.Repeat("d", 40)
				j.record(Event{Merge: &done}, see(l[0], review(l[0], "codex", "clean")), see(l[1], review(l[1], "codex", "findings", bug(l[1]))))
				claim(j, l[1], "manual")
			}},
		{name: "about to merge", turn: "github", code: "auto_merge", reason: "crq merges it in a moment.", since: 5 * time.Second,
			play: func(j *journal, p Pull) { j.record(merge, see(p, review(p, "codex", "clean"))) }},

		{name: "the fixer gave up", turn: "you", code: "fix_gave_up", reason: "The fixer tried once. Its commit did not pass the checks.", since: 10 * time.Second,
			play: func(j *journal, p Pull) {
				j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(true), FixAttempts: new(1)}}}, see(p, review(p, "codex", "findings", bug(p))))
				r := claim(j, p, "codex")
				w := WorkEvent{Target: p.Target, Host: "desk", Receipt: r}
				for _, step := range []struct{ action, outcome string }{{"start", ""}, {"bind", ""}, {"failed", OutcomeChecks}, {"ack", OutcomeChecks}} {
					next := w
					if next.Action, next.Outcome = step.action, step.outcome; step.action == "ack" {
						next.Reason = "the fixer settled it"
					}
					j.record(Event{Work: &next})
				}
			}},
		{name: "draft", turn: "parked", code: "draft", reason: "It is a draft.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				p.Draft = true
				j.record(see(p))
				p.Head = head2
				j.record(see(p))
			}},
		{name: "excluded", turn: "parked", code: "excluded", reason: "Not reviewed: author is skipped.", since: 5 * time.Second,
			play: func(j *journal, p Pull) {
				p.SkipReason = "author is skipped"
				j.record(see(p))
			}},
		{name: "the lowest layer is behind", turn: "parked", code: "stack_parent", reason: "Waits for o/r#1, which is below it in the stack.", since: -1, waitsFor: "o/r#1", pr: 3,
			play: func(j *journal, p Pull) {
				l := stack(p, 3)
				l[0].Behind, l[0].Merge = true, "fix"
				j.record(see(l[0]), see(l[1]), see(l[2]))
			}},
		{name: "the layer below is held", turn: "parked", code: "stack_parent", reason: "Waits for o/r#1, which is below it in the stack.", since: 7 * time.Second, waitsFor: "o/r#1", pr: 2,
			play: func(j *journal, p Pull) {
				l := stack(p, 2)
				j.record(see(l[0]), see(l[1]), Event{Hold: &Hold{Target: p.Target, Reason: "later"}})
			}},
		{name: "a claim on another layer failed", turn: "parked", code: "stack_claim", reason: "Waits for the claim on o/r#2 to be settled, in the same stack.", since: 8 * time.Second, waitsFor: "o/r#2",
			play: func(j *journal, p Pull) {
				l := stack(p, 2)
				j.record(see(l[0], review(l[0], "codex", "clean")), see(l[1], review(l[1], "codex", "findings", bug(l[1]))))
				work(j, l[1], claim(j, l[1], "manual"), "failed", "")
			}},
	}
	var seen []string
	for _, tc := range scenes {
		seen = append(seen, tc.turn+" "+tc.code)
		t.Run(tc.name, func(t *testing.T) {
			j, p := nativeJournal(t)
			tc.play(j, p)
			p.PR = cmp.Or(tc.pr, 1)
			at := j.s.Now
			if tc.at != 0 {
				at = base.Add(tc.at)
			}
			states := j.both()
			if tc.code == "disputed_findings" { // its two rounds are not in the journal
				states = states[:1]
			}
			for i, s := range states {
				d, err := s.Why(p.Repo, p.PR, at)
				if err != nil {
					t.Fatal(err)
				}
				if tc.live != nil {
					tc.live(&d)
				}
				want := Turn{Turn: tc.turn, Code: tc.code, Reason: tc.reason, WaitsFor: tc.waitsFor}
				if tc.since >= 0 {
					want.Since = base.Add(tc.since)
				}
				got := s.Turn(d, at)
				got.Reviewer = ""
				if got.Turn != want.Turn || got.Code != want.Code || got.Reason != want.Reason || got.WaitsFor != want.WaitsFor || !got.Since.Equal(want.Since) {
					t.Fatalf("state %d, decision %s (%s):\n got %+v\nwant %+v", i, d.Action, d.Reason, got, want)
				}
				// A restart reads everything again. Until then nothing moves.
				if tc.live == nil && i == 0 && tc.code != "disputed_findings" {
					j.record(Event{Invalidate: []Target{s.Jobs[p.Key()].Pull.Target}})
					if d, err = j.s.Why(p.Repo, p.PR, j.s.Now); err != nil {
						t.Fatal(err)
					}
					if again := j.s.Turn(d, latest(at, j.s.Now)); again.Code != tc.code {
						t.Fatalf("became %s while it is read again", again.Code)
					}
				}
			}
		})
	}

	// The contract names exactly these.
	doc, err := os.ReadFile("../../docs/v3-dashboard-api.md")
	if err != nil {
		t.Fatal(err)
	}
	var documented []string
	for _, row := range regexp.MustCompile("(?m)^`(you|nobody|agent|reviewer|github|parked)` \\| (`[a-z_]+`.*)$").FindAllStringSubmatch(string(doc), -1) {
		for _, code := range regexp.MustCompile("`([a-z_]+)`").FindAllStringSubmatch(row[2], -1) {
			documented = append(documented, row[1]+" "+code[1])
		}
	}
	slices.Sort(seen)
	slices.Sort(documented)
	if seen = slices.Compact(seen); !slices.Equal(seen, documented) {
		t.Fatalf("the contract and the turns differ:\n%s\n\n%s", strings.Join(documented, "\n"), strings.Join(seen, "\n"))
	}
}

func TestOnlyANewManualClaimNamesItsAgent(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "findings", Observed: base, Findings: []Finding{{ID: "one", Title: "bug", Head: p.Head}}}}})
	claim := func(version uint8, machine, agent string) error {
		return j.s.Check(Event{At: j.s.Now, Version: version, Work: &WorkEvent{Target: p.Target, Action: "claim", Host: "agent-1", Runner: "manual",
			Lease: Duration(ManualLease), FixBase: p.Head, Machine: machine, Agent: agent}})
	}
	if err := errors.Join(claim(JournalVersion, "desk", "Claude"), claim(JournalVersion, "", ""), claim(21, "", "")); err != nil {
		t.Fatal(err)
	}
	if claim(21, "desk", "") == nil || claim(JournalVersion, "desk", "Claude\nand more") == nil {
		t.Fatal("an old record or a whole sentence named the agent")
	}
}

// A journal from before crq kept these times does not make every wait look new.
func TestNobodyInventsSinceWhen(t *testing.T) {
	j, p := nativeJournal(t)
	old := j.s.Jobs[p.Key()]
	old.gateSince, old.readySince = time.Time{}, time.Time{}
	look := func(merge, reason string) (gate, ready time.Time) {
		p.Merge, p.Reason = merge, reason
		j.record(Event{Pull: &p, Snapshot: true})
		return j.s.Jobs[p.Key()].gateSince, j.s.Jobs[p.Key()].readySince
	}
	if gate, ready := look("ready", ""); !gate.IsZero() || !ready.IsZero() {
		t.Fatal("ready since it was read again:", gate, ready)
	}
	if gate, _ := look("fix", "merge conflict"); !gate.Equal(j.s.Now) {
		t.Fatal("missed a change it did see:", gate)
	}
}

// Reading everything again must not make a reviewer that cannot be asked look
// like one that will be.
func TestARefusalOutlivesTheNextRead(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(Event{Invalidate: []Target{p.Target}})
	d, err := j.s.Why(p.Repo, p.PR, j.s.Now)
	if err != nil {
		t.Fatal(err)
	}
	d.Action, d.Blame.Reviewer, d.Reviewers[0].Status, d.Reviewers[0].Reason = "blocked", "codex", "not_asked", "not asked: GitHub said no"
	if got := j.s.Turn(d, j.s.Now); got.Code != "reviewer_refused" || got.Reason != "crq cannot ask Codex. Run crq why to see what stops it." {
		t.Fatalf("%+v", got)
	}
}
