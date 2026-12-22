package writer

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

func aliasPilotReviewer(p v3.Policy, from, to string) {
	p.Reviewers[to] = p.Reviewers[from]
	delete(p.Reviewers, from)
	rule := p.Rules[0].Reviewers
	rule[to] = rule[from]
	delete(rule, from)
}

type reactionPilot struct {
	*pilotGateway
	login           string
	ack, unreadable int64
}

func (g *reactionPilot) ListCommentReactions(_ context.Context, _ string, id int64) ([]gh.Reaction, error) {
	if id == g.unreadable {
		return nil, context.DeadlineExceeded
	}
	var r gh.Reaction
	r.User.Login = "other"
	if id == g.ack {
		r.User.Login = g.login
	}
	return []gh.Reaction{r}, nil
}

func TestSilentRetryRequiresCompleteReactionCheck(t *testing.T) {
	ctx := t.Context()
	_, gw, policy := pilotFleet(t)
	policy.Rules[0].Scope.Repo = "o/r"
	window := v3.Duration(3 * time.Hour)
	policy.Rules[0].Deadline = &window
	delete(policy.Rules[0].Reviewers, "coderabbit")
	m := v3.Import{SHA256: strings.Repeat("a", 64), Repos: []string{"o/r"}, Policy: policy,
		Primary: "coderabbit", WriterHost: "host", FenceID: "pilot"}
	client := &reactionPilot{pilotGateway: gw, login: policy.Reviewers["codex"].Login}
	start := time.Now().UTC().Add(-31 * time.Minute)
	p, reviews, err := github.Observe(ctx, client, policy, "o/r", 1, start)
	if err != nil {
		t.Fatal(err)
	}
	req := v3.Request{Target: p.Target, Reviewer: "codex"}
	type reactionRead struct{ ack, unreadable int64 }
	for _, final := range []reactionRead{{501, 0}, {502, 0}, {502, 501}} {
		dir := filepath.Join(t.TempDir(), "pilot")
		log, err := journal.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		retry := start.Add(15 * time.Minute)
		for _, event := range []v3.Event{
			{At: start, Import: &m}, {At: start, Pull: &p, Snapshot: true, Reviews: reviews},
			{At: start, Reserve: &req},
			{At: start, Delivery: &v3.Delivery{Handoff: 3, Status: "posted", CommentID: 501, CreatedAt: start, Actor: "operator"}},
			{At: retry, Reserve: &req},
			{At: retry, Delivery: &v3.Delivery{Handoff: 5, Status: "posted", CommentID: 502, CreatedAt: retry, Actor: "operator"}},
		} {
			if err := log.Apply(event); err != nil {
				t.Fatal(err)
			}
		}
		c := newControl(log)
		c.active = &authority{scope: &m, client: client}
		check := func(s *v3.State) {
			t.Helper()
			d, err := s.Why("o/r", 1, time.Now())
			ack := s.Commands()[1].Ack
			incomplete := client.unreadable != 0 && client.ack == 0
			if err != nil || len(s.PendingReviews()) != 1 || d.Reviewers[0].AnsweredHead != "" ||
				(d.Action == "blocked") != (client.ack == 0 && !incomplete) || (ack == nil) != incomplete ||
				ack != nil && ack.CommentID != client.ack || s.NextCommand("codex", time.Now()) != nil {
				t.Fatalf("reaction %d, recorded %+v, decision %+v, err %v", client.ack, ack, d, err)
			}
		}
		// One missing page cannot prove silence. A positive reaction
		// on either comment can still clear an earlier stall.
		for _, step := range []reactionRead{{0, 501}, {0, 502}, {}, final} {
			client.ack, client.unreadable = step.ack, step.unreadable
			if err := c.observe(ctx, client, "o/r", 1); err != nil {
				t.Fatal(err)
			}
			log.Read(check)
		}
		if err := log.Close(); err != nil {
			t.Fatal(err)
		}
		log, err = journal.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		log.Read(check)
		log.Close()
	}
}

func TestCutoverValidatesDispatchIdentityBeforeTransfer(t *testing.T) {
	ctx := t.Context()
	for name, change := range map[string]func(*v3.Reviewer){
		"bare login":      func(r *v3.Reviewer) { r.Login = strings.TrimSuffix(r.Login, "[bot]") },
		"wrong command":   func(r *v3.Reviewer) { r.Command = "unconfigured command" },
		"missing command": func(r *v3.Reviewer) { r.Command = "" },
		"wrong check":     func(r *v3.Reviewer) { r.AppSlug, r.CheckName = "other", "review" },
	} {
		t.Run(name, func(t *testing.T) {
			f, _, p := pilotFleet(t)
			aliasPilotReviewer(p, "codex", "assistant")
			cfg := p.Reviewers["assistant"]
			change(&cfg)
			p.Reviewers["assistant"] = cfg
			if _, err := f.take(ctx, filepath.Join(t.TempDir(), "pilot"), false, p, "", []string{"o/r"}, false); err == nil || !strings.Contains(err.Error(), "o/r needs") {
				t.Fatalf("expected reviewer validation before transfer: %v", err)
			}
			if st, err := f.load(ctx); err != nil || !f.service.EnrollmentIn(st, "o/r").Enabled {
				t.Fatalf("refusal disturbed v2 ownership: %v", err)
			}
		})
	}
	f, _, p := pilotFleet(t)
	aliasPilotReviewer(p, "coderabbit", "subscription")
	repos := []string{"o/other"}
	if _, err := f.take(ctx, t.TempDir(), true, p, "", repos, false); err == nil {
		t.Fatal("metered alias bypassed the account grant")
	}
	if _, err := f.take(ctx, t.TempDir(), true, p, "", repos, true); err != nil {
		t.Fatalf("valid metered alias: %v", err)
	}
	cfg := p.Reviewers["subscription"]
	cfg.Slots = 2
	p.Reviewers["subscription"] = cfg
	if _, err := f.take(ctx, t.TempDir(), true, p, "", repos, true); err == nil {
		t.Fatal("metered alias bypassed slot enforcement")
	}
}

type throttledPilot struct {
	*pilotGateway
	reset time.Time
	calls int
}

func (g *throttledPilot) PostIssueCommentOnce(context.Context, string, int, string) (gh.IssueComment, error) {
	g.calls++
	return gh.IssueComment{}, &gh.CommentRefusal{Status: 429, RetryAt: g.reset}
}

func TestDispatchThrottleSurvivesRestart(t *testing.T) {
	ctx, dir := t.Context(), filepath.Join(t.TempDir(), "pilot")
	f, gw, p := pilotFleet(t)
	aliasPilotReviewer(p, "codex", "assistant")
	cfg := p.Reviewers["assistant"]
	cfg.Login = strings.ToUpper(cfg.Login)
	p.Reviewers["assistant"] = cfg
	client := &throttledPilot{pilotGateway: gw, reset: time.Now().UTC().Add(3 * time.Minute)}
	f.client = client
	if _, err := f.take(ctx, dir, false, p, "", []string{"o/r"}, false); err != nil {
		t.Fatal(err)
	}
	store, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var scope v3.Import
	store.Read(func(s *v3.State) { scope = *s.Imported })
	c := newControl(store)
	c.active, err = f.bind(ctx, &scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.observe(ctx, client, "o/r", 1); err != nil {
		t.Fatal(err)
	}
	var cmd v3.Command
	cmd.Handoff, err = store.Update(func(s *v3.State, now time.Time) (v3.Event, error) {
		next := s.NextCommand("assistant", now)
		if next == nil {
			t.Fatal("no aliased command")
		}
		cmd = *next
		return v3.Event{Reserve: &cmd.Request}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.executeCommand(ctx, cmd, false); err != nil || client.calls != 1 {
		t.Fatalf("dispatch: %v, calls=%d", err, client.calls)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var second v3.Pull
	store.Read(func(s *v3.State) { second = s.Jobs[cmd.Key()].Pull })
	second.PR++
	if err := store.Apply(v3.Event{Pull: &second, Snapshot: true}); err != nil {
		t.Fatal(err)
	}
	store.Read(func(s *v3.State) {
		prev := s.Commands()[0]
		if prev.ReviewerConfig.Login != strings.ToLower(cfg.Login) || prev.Unconfirmed() || !prev.Outcome.GatewayThrottle || !prev.ChargedAt.IsZero() || len(s.PendingReviews()) != 0 ||
			!s.Last["assistant"].IsZero() || s.NextCommand("assistant", client.reset.Add(-time.Second)) != nil {
			t.Fatalf("throttle leaked capacity, spent quota or allowed a retry: %+v", prev)
		}
		if retry := s.NextCommand("assistant", client.reset); retry == nil || retry.Request != cmd.Request {
			t.Fatalf("did not retry the original request at reset: %+v", retry)
		}
	})
}
