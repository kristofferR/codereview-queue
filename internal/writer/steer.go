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
}

func (c *control) steer(w http.ResponseWriter, r *http.Request, change func(*v3.State, steering) (v3.Event, error)) {
	var in steering
	if !decodeRequest(w, r, &in) {
		return
	}
	ack(w, func(ctx context.Context) error {
		if !v3.ValidRepo(in.Repo) || in.PR <= 0 {
			return errors.New("expected owner/repo and a positive PR number")
		}
		c.store.Read(func(s *v3.State) { in.Repo = s.CurrentRepo(in.Repo) })
		if in.Head != "" && c.agentEnabled(in.Repo) {
			// Somebody looked at this commit. GitHub may already have the next.
			if err := c.intake.RefreshOnce(ctx, in.Repo, in.PR); err != nil {
				return fmt.Errorf("could not check that it is still at %s: %w", in.Head, err)
			}
		} else if _, err := c.meet(ctx, in.Repo, in.PR, ""); err != nil { // opened a moment ago
			return err
		}
		return c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
			j := s.Jobs[in.Key()]
			if j == nil {
				return v3.Event{}, errors.New("crq does not review " + in.Key())
			}
			if in.Head != "" && in.Head != j.Pull.Head {
				return v3.Event{}, errors.New(in.Key() + " is now at " + j.Pull.Head)
			}
			in.Head = j.Pull.Head
			return change(s, in)
		})
	}(r.Context()))
}

// steeringCommand reads hold, unhold and prioritize.
func steeringCommand(cmd string, args []string) (method, path string, body []byte, err error) {
	usage := errors.New("usage: " + cmd + " REPO PR")
	if cmd == "hold" {
		usage = errors.New("usage: hold REPO PR --reason TEXT")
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
	path = "/api/prioritize"
	if cmd != "prioritize" {
		path = "/api/hold"
	}
	if cmd == "hold" {
		fs.StringVar(&in.Reason, "reason", "", "why")
	}
	if fs.Parse(args) != nil || fs.NArg() != 0 || cmd == "hold" && strings.TrimSpace(in.Reason) == "" {
		return "", "", nil, usage
	}
	body, err = json.Marshal(in)
	return http.MethodPost, path, body, err
}
