package writer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

// resolveFixed resolves the threads that unattended fixes were made for. It runs in
// the sender goroutine, before a merge, and writes once at most: a read can take a
// while, and others wait for their reviews. What it records wakes the sender again.
func (c *control) resolveFixed(parent context.Context) {
	client, ok := c.active.client.(threadClient)
	if !ok || c.active.check == nil || c.intake == nil {
		return
	}
	now := time.Now().UTC()
	if c.fixedNext == nil {
		c.fixedNext = map[string]time.Time{}
	}
	maps.DeleteFunc(c.fixedNext, func(_ string, at time.Time) bool { return !now.Before(at) })
	due := func() (next []v3.FixedThread) {
		c.store.Read(func(s *v3.State) {
			next = s.NextFixed(func(id string) bool { return now.Before(c.fixedNext[id]) }, now)
		})
		return next
	}
	next := due()
	if len(next) == 0 {
		return
	}
	target := next[0].Target
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	// Its reviewer may have written since the last read, or a person.
	if err := c.intake.Refresh(ctx, target.Repo, target.PR); err != nil {
		if parent.Err() == nil {
			fmt.Fprintf(os.Stderr, "crq: read %s before resolving its threads: %v\n", target.Key(), err)
		}
		c.fixedNext[target.Key()] = now.Add(tidyRetry)
		return
	}
	if next = due(); len(next) == 0 || next[0].Key() != target.Key() {
		return
	}
	f := next[0]
	wrote, err := c.resolveThread(ctx, client, f)
	if wrote {
		return // it is reserved now, and comes first the next time
	}
	pause := tidyRetry
	if errors.Is(err, gh.ErrUnconfirmed) {
		pause = time.Minute // only to find out what became of it
	}
	c.fixedNext[f.Thread] = now.Add(pause)
	if err != nil && parent.Err() == nil {
		fmt.Fprintf(os.Stderr, "crq: resolve a thread of %s: %v\n", target.Key(), err)
	}
	c.intake.Hint(target.Repo, target.PR)
}

// fixedLine is what crq writes in such a thread, once.
func fixedLine(commit string) string { return "Fixed in " + commit[:7] + "." }

// resolveThread writes the line, or resolves the thread if that has been done. It
// looks at the thread itself first, because only that shows who has a say in it, and
// what became of a try whose answer was lost. wrote means that the line is there now.
func (c *control) resolveThread(ctx context.Context, client threadClient, f v3.FixedThread) (wrote bool, err error) {
	id := strings.TrimPrefix(f.Thread, "thread:")
	var login string
	var lines []string
	c.store.Read(func(s *v3.State) {
		login = s.Policy.Reviewers[f.Reviewer].Login
		// crq writes with a person's account, so a line can only be its own if it
		// has begun to write one, for this fix or an earlier one.
		if j := s.Jobs[f.Key()]; j != nil && f.Said {
			for _, fix := range j.Fixes() {
				if fix.Result == "pushed" {
					lines = append(lines, fixedLine(fix.Commit))
				}
			}
		}
	})
	record := func(status, reason string) error {
		f.Status, f.Reason, f.RetryAt = status, reason, time.Time{}
		if status == v3.ThreadBlocked {
			f.RetryAt = time.Now().UTC().Add(tidyRetry)
		}
		return c.write(func(*v3.State, time.Time) (v3.Event, error) { return v3.Event{Fixed: &f}, nil })
	}
	leave := func(why string) error {
		if err := record(v3.ThreadLeft, why); err != nil {
			return err
		}
		c.logThread(f, "%s does not report %q any more. crq leaves its thread alone, because %s.", v3.ReviewerTitle(f.Reviewer), f.Title, why)
		return nil
	}
	resolved := func() error {
		if err := record(v3.ThreadResolved, ""); err != nil {
			return err
		}
		c.logThread(f, "%s looked at it and does not report %q any more. Its thread is resolved.", v3.ReviewerTitle(f.Reviewer), f.Title)
		return nil
	}

	t, err := gh.ReadThread(ctx, client, id)
	if errors.Is(err, gh.ErrNoThread) {
		return false, leave("it is gone")
	}
	if err != nil {
		return false, err
	}
	reserved := f.Status == v3.ThreadReserved
	changed := !t.Is(f.Repo, f.PR) || t.Closed || t.Head != f.Head
	switch {
	case !reserved && (t.Resolved || changed):
		return false, nil // the pull request is read again first
	case t.Resolved:
		return false, resolved()
	case changed:
		return false, record(v3.ThreadBlocked, "the pull request changed first")
	}
	answered, why := whoHasASay(t, login, lines)
	if why != "" {
		return false, leave(why)
	}
	// A line whose answer was lost may be there without being shown yet. Then the
	// thread is resolved without it, rather than written to twice.
	write := !answered && !f.Said
	if !reserved {
		f.Said = true
		if err := record(v3.ThreadReserved, ""); err != nil {
			return false, err
		}
	}
	if err = c.active.check(ctx, f.Target, true); err == nil {
		c.store.Read(func(s *v3.State) { err = s.CanResolve(f, time.Now().UTC()) })
	}
	if err != nil {
		f.Said = !write
		return false, errors.Join(record(v3.ThreadBlocked, "the pull request or its rules changed first"), err)
	}
	if write {
		_, err = gh.ReplyOnce(ctx, client, id, fixedLine(f.Commit))
	} else {
		var done []gh.ResolvedThread
		if done, err = gh.ResolveThreads(gh.Once(ctx), client, []string{id}); err == nil && (len(done) != 1 || !done[0].Resolved) {
			err = errors.New("GitHub left it open")
		}
	}
	switch {
	case errors.Is(err, gh.ErrUnconfirmed):
		return false, err // it stays reserved, and the next look says what happened
	case errors.Is(err, gh.ErrNotAdministered):
		return false, leave(err.Error())
	case err != nil:
		f.Said = !write
		return false, errors.Join(record(v3.ThreadBlocked, "GitHub refused it"), err)
	case write:
		return true, nil
	}
	return false, resolved()
}

// whoHasASay reports whether one of these lines is there already, and why the
// thread is not crq's to resolve. Everything else from crq's account is a person's.
func whoHasASay(t gh.Thread, reviewer string, lines []string) (answered bool, why string) {
	theirs := func(comment gh.ThreadComment) bool {
		return comment.Bot && strings.EqualFold(dialect.NormalizeBotName(comment.Login), dialect.NormalizeBotName(reviewer))
	}
	switch {
	case t.Total > len(t.Comments):
		return false, "there is too much in it"
	case len(t.Comments) == 0 || !theirs(t.Comments[0]):
		return false, "its reviewer did not begin it"
	}
	for i, comment := range t.Comments {
		switch theirs := theirs(comment); {
		case theirs && i > 0:
			return false, "its reviewer wrote more in it" // which may be that it is not fixed
		case theirs:
		case comment.Mine && !answered && slices.Contains(lines, strings.TrimSpace(comment.Body)):
			answered = true
		default:
			return false, "somebody else wrote in it"
		}
	}
	return answered, ""
}

// logThread adds to the log of a fix, if that is still there.
func (c *control) logThread(f v3.FixedThread, format string, args ...any) {
	if c.dir == "" {
		return
	}
	if _, err := os.Lstat(autofix.LogPath(c.dir, f.Receipt)); err != nil {
		return
	}
	if log, err := autofix.OpenLog(c.dir, f.Receipt); err == nil {
		log.Say(format, args...)
		log.Close()
	}
}
