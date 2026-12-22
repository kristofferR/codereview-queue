package writer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/dispatch"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
)

type tidyClient interface {
	github.Observer
	DeleteRequestOnce(context.Context, gh.CommentDeletion) error
}

const (
	tidyBatch = 10
	tidyRetry = 10 * time.Minute
)

// tidyRequests deletes the writer's own request comments once they are spent,
// for one pull request at a time. It runs in the sender goroutine, so a
// deletion never races a request.
func (c *control) tidyRequests(ctx context.Context) {
	client, ok := c.active.client.(tidyClient)
	if !ok || c.active.check == nil {
		return
	}
	if c.tidyNext == nil {
		c.tidyNext = map[string]time.Time{}
	}
	now := time.Now().UTC()
	var spent []v3.Command
	c.store.Read(func(s *v3.State) {
		spent = s.NextTidy(func(key string) bool { return now.Before(c.tidyNext[key]) }, now)
	})
	if len(spent) == 0 {
		return
	}
	if len(spent) > tidyBatch {
		spent = spent[:tidyBatch]
	}
	key := spent[0].Key()
	c.tidyNext[key] = now.Add(time.Minute)
	if err := c.tidyPull(ctx, client, spent); err != nil && ctx.Err() == nil {
		c.tidyNext[key] = now.Add(tidyRetry)
		fmt.Fprintf(os.Stderr, "crq-v3: tidying %s: %v\n", key, err)
	}
}

// tidyPull reads the pull request's comments once and settles each request
// against what is there now. That read also settles a deletion whose answer
// was lost: the comment is gone, or it is not.
func (c *control) tidyPull(parent context.Context, client tidyClient, spent []v3.Command) error {
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()
	comments, err := github.ReceiptComments(ctx, client, spent[0].Target, "")
	if err != nil {
		return errors.New("could not read the pull request's comments")
	}
	for _, cmd := range spent {
		t := v3.Tidy{Handoff: cmd.Handoff}
		body, known := dispatch.RequestBody(cmd)
		i := slices.IndexFunc(comments, func(live github.DispatchComment) bool { return live.ID == cmd.Outcome.CommentID })
		switch {
		case i < 0 && cmd.Removed():
			t.Status = v3.TidyDeleted
		case i < 0:
			t.Status, t.Reason = v3.TidySkipped, "somebody else removed it"
		case !known || !comments[i].Owner || !strings.EqualFold(comments[i].User.Login, cmd.Outcome.Actor) || comments[i].Body != body:
			t.Status, t.Reason = v3.TidySkipped, "not the comment this writer posted, or edited since"
		case cmd.Removed():
			t.Status, t.Reason, t.RetryAt = v3.TidyBlocked, "the deletion did not go through", time.Now().UTC().Add(tidyRetry)
		default:
			if err := c.deleteRequest(ctx, client, cmd, body); err != nil {
				return err
			}
			continue
		}
		if err := c.recordTidy(t); err != nil {
			return err
		}
	}
	return nil
}

func (c *control) recordTidy(t v3.Tidy) error {
	return c.write(func(*v3.State, time.Time) (v3.Event, error) { return v3.Event{Tidy: &t}, nil })
}

func (c *control) deleteRequest(ctx context.Context, client tidyClient, cmd v3.Command, body string) error {
	t := v3.Tidy{Handoff: cmd.Handoff, Status: v3.TidyReserved}
	if err := c.recordTidy(t); err != nil {
		return err
	}
	err := c.active.check(ctx, cmd.Target, false)
	c.store.Read(func(s *v3.State) {
		if err == nil {
			err = s.CanDelete(cmd.Handoff)
		}
	})
	if err != nil {
		err = &gh.CommentRefusal{Status: 409, Local: true} // nothing was sent
	} else {
		err = client.DeleteRequestOnce(ctx, gh.CommentDeletion{Repo: cmd.Repo, PR: cmd.PR, CommentID: cmd.Outcome.CommentID,
			Author: cmd.Outcome.Actor, Body: body})
	}
	refusal, refused := err.(*gh.CommentRefusal)
	switch {
	case err == nil:
		t.Status = v3.TidyDeleted
	case refused && refusal.Valid():
		t.Status, t.Reason, t.RetryAt = v3.TidyBlocked, refusal.Error(), time.Now().UTC().Add(tidyRetry)
		if refusal.RetryAt.After(t.RetryAt) {
			t.RetryAt = refusal.RetryAt
		}
	default:
		return err // the next read says whether the comment is gone
	}
	return errors.Join(c.recordTidy(t), err)
}
