package writer

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// steering is a person's word about one pull request. Head is optional and
// refuses the change if the pull request has moved on.
type steering struct {
	v3.Target
	Reason  string `json:"reason,omitempty"`
	Release bool   `json:"release,omitempty"`
	Undo    bool   `json:"undo,omitempty"`
}

func (c *control) steeringRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/hold", func(w http.ResponseWriter, r *http.Request) {
		c.steer(w, r, func(s *v3.State, in steering) (v3.Event, error) {
			h := &v3.Hold{Target: in.Target, Reason: strings.TrimSpace(in.Reason), Release: in.Release}
			if in.Release && s.Jobs[in.Key()].Hold == "" {
				return v3.Event{}, errors.New("it is not on hold")
			}
			return v3.Event{Hold: h}, checkV2Hold(s, h)
		})
	})
	mux.HandleFunc("POST /api/prioritize", func(w http.ResponseWriter, r *http.Request) {
		c.steer(w, r, func(_ *v3.State, in steering) (v3.Event, error) {
			return v3.Event{Prioritize: &in.Target}, nil
		})
	})
	mux.HandleFunc("POST /api/cancel", func(w http.ResponseWriter, r *http.Request) {
		var in steering
		if !decodeRequest(w, r, &in) {
			return
		}
		if in.Head == "" { // it is about one commit, so make sure that it is still the latest
			c.store.Read(func(s *v3.State) {
				if j := s.Jobs[v3.Key(s.CurrentRepo(in.Repo), in.PR)]; j != nil {
					in.Head = j.Pull.Head
				}
			})
		}
		ack(w, c.steerTo(r.Context(), &in.Target, func(*v3.State) (v3.Event, error) {
			return v3.Event{Cancel: &v3.Cancel{Target: in.Target, Undo: in.Undo}}, nil
		}))
	})
}

func (c *control) steer(w http.ResponseWriter, r *http.Request, change func(*v3.State, steering) (v3.Event, error)) {
	var in steering
	if !decodeRequest(w, r, &in) {
		return
	}
	ack(w, c.steerTo(r.Context(), &in.Target, func(s *v3.State) (v3.Event, error) { return change(s, in) }))
}

// steerTo records a person's change to one pull request, and fills in its
// current name and commit. With a commit, it is refused if there is a newer one.
func (c *control) steerTo(ctx context.Context, in *v3.Target, change func(*v3.State) (v3.Event, error)) error {
	if err := c.readFor(ctx, in); err != nil {
		return err
	}
	return c.write(func(s *v3.State, now time.Time) (v3.Event, error) {
		if _, err := seen(s, in); err != nil {
			return v3.Event{}, err
		}
		e, err := change(s)
		if err != nil {
			return e, notNow(err)
		}
		e.At, e.Version = now, v3.JournalVersion
		if err := s.Check(e); err != nil && !errors.Is(err, v3.ErrSending) {
			return e, notNow(err)
		}
		e.At, e.Version = time.Time{}, 0
		return e, nil
	})
}

// readFor looks at GitHub for a person who is about to change something.
func (c *control) readFor(ctx context.Context, in *v3.Target) error {
	if !v3.ValidRepo(in.Repo) || in.PR <= 0 {
		return errors.New("expected owner/repo and a positive PR number")
	}
	c.store.Read(func(s *v3.State) { in.Repo = s.CurrentRepo(in.Repo) })
	if in.Head != "" && c.agentEnabled(in.Repo) {
		// Somebody looked at this commit. GitHub may already have the next.
		if err := c.intake.RefreshOnce(ctx, in.Repo, in.PR); err != nil {
			return unread(fmt.Errorf("could not check that it is still at %s: %w", in.Head, err))
		}
	} else if _, err := c.meet(ctx, in.Repo, in.PR, ""); err != nil { // opened a moment ago
		return err
	}
	return nil
}

// seen finds the pull request a person looked at, and refuses if it has another
// commit by now.
func seen(s *v3.State, in *v3.Target) (*v3.Job, error) {
	in.Repo = s.CurrentRepo(in.Repo)
	j := s.Jobs[in.Key()]
	if j == nil {
		return nil, &refusedAction{http.StatusNotFound, "unknown", errors.New("crq does not review " + in.Key())}
	}
	if in.Head != "" && in.Head != j.Pull.Head {
		return nil, &refusedAction{http.StatusConflict, "moved", errors.New(in.Key() + " is now at " + j.Pull.Head)}
	}
	in.Head = j.Pull.Head
	return j, nil
}

// steeringCommand reads hold, unhold, prioritize and cancel.
func steeringCommand(cmd string, args []string) (method, path string, body []byte, err error) {
	usage := errors.New("usage: " + cmd + " REPO PR")
	if cmd == "hold" {
		usage = errors.New("usage: hold REPO PR --reason TEXT")
	}
	if cmd == "cancel" {
		usage = errors.New("usage: cancel REPO PR [HEAD] [--undo]")
	}
	if len(args) < 2 {
		return "", "", nil, usage
	}
	in := steering{Release: cmd == "unhold"}
	if in.Repo, in.PR, err = parseTarget(args[0], args[1]); err != nil {
		return "", "", nil, err
	}
	if args = args[2:]; len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		in.Head, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	path = "/api/hold"
	switch cmd {
	case "prioritize", "cancel":
		path = "/api/" + cmd
	}
	switch cmd {
	case "hold":
		fs.StringVar(&in.Reason, "reason", "", "why")
	case "cancel":
		fs.BoolVar(&in.Undo, "undo", false, "go on with the round")
	}
	if fs.Parse(args) != nil || fs.NArg() != 0 || cmd == "hold" && strings.TrimSpace(in.Reason) == "" {
		return "", "", nil, usage
	}
	body, err = json.Marshal(in)
	return http.MethodPost, path, body, err
}
