package writer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
	"github.com/kristofferR/codereview-queue/internal/v3/prcommand"
)

type prCommandClient interface {
	github.Observer
	CheckReactionGateway(context.Context) error
	ReactOnce(ctx context.Context, repo string, commentID int64, content string) error
	PostIssueCommentOnce(ctx context.Context, repo string, pr int, body string) (gh.IssueComment, error)
}

type pullKey struct {
	repo string
	pr   int
}

// prCommands holds comments between the observation that read them and the
// goroutine that runs them. Losing it is safe: a comment stays unused until
// the journal has it, and every observation offers the unused ones again.
type prCommands struct {
	mu      sync.Mutex
	waiting map[pullKey][]github.PersonComment
	wake    chan struct{}
}

// offerPRCommands picks the unused commands out of an observation. It never
// calls GitHub, so an ordinary comment costs nothing. The journal says which
// repositories take commands.
func (c *control) offerPRCommands(repo string, pr int, comments []github.PersonComment) {
	p := &c.commands
	var unused []github.PersonComment
	oldest := time.Now().Add(-v3.PRCommandWindow)
	c.store.Read(func(s *v3.State) {
		if !s.TakesCommands(repo) {
			return
		}
		for _, comment := range comments {
			if _, _, ok := prcommand.Parse(comment.Body); ok && comment.CreatedAt.After(oldest) && !s.PRCommandHandled(comment.ID) {
				unused = append(unused, comment)
			}
		}
	})
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(unused) == 0 {
		delete(p.waiting, pullKey{repo, pr})
		return
	}
	if p.waiting == nil {
		p.waiting = map[pullKey][]github.PersonComment{}
	}
	p.waiting[pullKey{repo, pr}] = unused
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (c *control) runPRCommands(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.commands.wake:
		}
		c.drainPRCommands(ctx)
	}
}

func (c *control) drainPRCommands(ctx context.Context) {
	p := &c.commands
	p.mu.Lock()
	waiting := p.waiting
	p.waiting = nil
	p.mu.Unlock()
	for key, comments := range waiting {
		for _, comment := range comments {
			if ctx.Err() != nil {
				return
			}
			if err := c.runPRCommand(ctx, key, comment); err != nil {
				if ctx.Err() == nil {
					fmt.Fprintf(os.Stderr, "crq-v3: %s command in comment %d: %v\n", v3.Key(key.repo, key.pr), comment.ID, err)
				}
				break // later commands must not overtake this one, the next observation offers them all again
			}
		}
	}
}

// runPRCommand uses up one comment. It returns an error only while the
// comment is still unused. After that the answer gets a single attempt.
func (c *control) runPRCommand(parent context.Context, key pullKey, comment github.PersonComment) error {
	var target v3.Target
	var revision uint64
	read := func(s *v3.State) {
		if j := s.Jobs[v3.Key(key.repo, key.pr)]; j != nil && !j.Pull.Closed && !s.PRCommandHandled(comment.ID) {
			target, revision = j.Pull.Target, j.Revision
		}
	}
	if c.store.Read(read); target.PR == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	client, ok := c.active.client.(prCommandClient)
	if !ok || client.CheckReactionGateway(ctx) != nil {
		return errors.New("answering commands needs a gateway that can add reactions, update crq serve")
	}
	if err := c.active.check(ctx, target, false); err != nil {
		return err
	}
	// GitHub's word on the comment comes last. A webhook about a later edit
	// changes the revision, and then this body no longer counts.
	c.store.Read(read)
	permitted, err := github.HasWriteAccess(ctx, client, key.repo, key.pr, comment)
	if err != nil {
		return fmt.Errorf("could not verify the author: %w", err)
	}
	name, reviewer, _ := prcommand.Parse(comment.Body)
	cmd := v3.PRCommand{CommentID: comment.ID, CreatedAt: comment.CreatedAt, Author: comment.Author, Name: name}
	err = c.write(func(s *v3.State, now time.Time) (v3.Event, error) {
		if j := s.Jobs[target.Key()]; j == nil || j.Revision != revision {
			return v3.Event{}, errors.New("the pull request changed while the author was being verified")
		}
		cmd.Target = target
		if reviewer != "" {
			for known := range s.Policy.Reviewers {
				if strings.EqualFold(known, reviewer) {
					cmd.Reviewer = known
				}
			}
		}
		var err error
		switch {
		case !permitted:
			cmd.Refused = v3.RefusedAccess
		case comment.Edited:
			cmd.Refused = v3.RefusedEdited
		case name == "":
			cmd.Refused = v3.RefusedUnknownCommand
		case reviewer != "" && cmd.Reviewer == "":
			cmd.Refused = v3.RefusedUnknownReviewer
		default:
			cmd.Refused, err = s.PRCommandRefusal(cmd, now)
		}
		return v3.Event{PRCommand: &cmd}, err
	})
	if err != nil {
		return err
	}
	c.answerPRCommand(context.WithoutCancel(parent), client, cmd)
	return nil
}

// The journal record is the reservation. Only the process that wrote it gets
// here, so a lost response or a crash can cost an answer but never repeat it.
func (c *control) answerPRCommand(parent context.Context, client prCommandClient, cmd v3.PRCommand) {
	ctx, cancel := context.WithTimeout(parent, 75*time.Second)
	defer cancel()
	reaction, reply := prcommand.Accepted, ""
	if cmd.Refused != "" {
		reaction, reply = prcommand.Refused, prcommand.Refusal(cmd.Refused)
	} else if cmd.Name == v3.CommandExplain {
		reply = c.explainPublicly(cmd.Repo, cmd.PR)
	}
	err := client.ReactOnce(ctx, cmd.Repo, cmd.CommentID, reaction)
	if reply != "" {
		_, replyErr := client.PostIssueCommentOnce(ctx, cmd.Repo, cmd.PR, prcommand.Body(reply, cmd.CommentID))
		err = errors.Join(err, replyErr)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "crq-v3: %s: answering comment %d: %v\n", cmd.Key(), cmd.CommentID, err)
	}
}

// explainPublicly leaves out what only the writer's host may see. A refused
// dispatch or an unreadable fleet record can carry local addresses.
func (c *control) explainPublicly(repo string, pr int) string {
	var d v3.Decision
	var err error
	c.store.Read(func(s *v3.State) {
		if d, err = s.Why(repo, pr, time.Now().UTC()); err != nil {
			return
		}
		reason := d.Reason
		c.dispatchStatus(&d)
		if d.Reason != reason {
			d.Reason = "the writer has a problem of its own, see crq why on its host"
		}
	})
	if err != nil {
		return ""
	}
	return prcommand.Explain(d)
}
