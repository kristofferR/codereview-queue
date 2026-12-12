package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

type control struct {
	store   *journal.Store
	intake  *intake.Scheduler
	mu      sync.Mutex
	changed chan struct{}
}

func newControl(store *journal.Store) *control {
	return &control{store: store, changed: make(chan struct{})}
}

type snapshot struct {
	Now      time.Time            `json:"now"`
	Sequence uint64               `json:"sequence"`
	Jobs     []v3.Decision        `json:"jobs"`
	Policy   v3.Policy            `json:"policy"`
	Usage    map[string]int64     `json:"usage"`
	Until    map[string]time.Time `json:"until"`
	Intake   *intake.Status       `json:"intake,omitempty"`
}

func overview(s *v3.State, now time.Time) snapshot {
	return snapshot{Now: now, Sequence: s.Seq, Jobs: s.Decisions(now), Policy: s.Policy, Usage: s.Usage, Until: s.Until}
}

var errUnchanged = errors.New("already current")

func (c *control) write(fn func(*v3.State, time.Time) (v3.Event, error)) error {
	err := c.store.Update(fn)
	if err == nil {
		c.mu.Lock()
		close(c.changed)
		c.changed = make(chan struct{})
		c.mu.Unlock()
	}
	return err
}

// Register before reading. A write between these two operations must be
// visible in the snapshot or close our channel. A deadline wakes the client
// even if the last agent disconnected hours earlier.
func (c *control) decision(ctx context.Context, repo string, pr int, wait bool) (v3.Decision, error) {
	for {
		c.mu.Lock()
		change := c.changed
		c.mu.Unlock()
		var d v3.Decision
		var err error
		c.store.Read(func(s *v3.State) {
			d, err = s.Why(repo, pr, time.Now().UTC())
		})
		if err != nil || !wait || d.Action != "wait" {
			return d, err
		}
		var timer <-chan time.Time
		if d.RecheckAt != nil {
			timer = time.After(time.Until(*d.RecheckAt))
		}
		select {
		case <-ctx.Done():
			return v3.Decision{}, ctx.Err()
		case <-change:
		case <-timer:
		}
	}
}

func (c *control) rule(id string, rule *v3.Rule) error {
	err := c.write(func(s *v3.State, now time.Time) (v3.Event, error) {
		p := s.Policy
		p.Rules = slices.Clone(p.Rules)
		i := slices.IndexFunc(p.Rules, func(r v3.Rule) bool { return r.ID == id })
		switch {
		case rule == nil && i < 0:
			return v3.Event{}, fmt.Errorf("unknown rule %q", id)
		case rule == nil:
			p.Rules = slices.Delete(p.Rules, i, i+1)
		case rule.Expires != nil && !rule.Expires.After(now):
			return v3.Event{}, errors.New("rule already expired")
		case i < 0:
			p.Rules = append(p.Rules, *rule)
		default:
			p.Rules[i] = *rule
		}
		return v3.Event{Policy: &p}, nil
	})
	// A PR named by an agent may have just opened. Don't wait for the
	// next discovery sweep. The scheduler enforces its allowlist and budget.
	if err == nil && rule != nil && c.intake != nil {
		for _, pr := range rule.Scope.PRs {
			c.intake.Hint(rule.Scope.Repo, pr)
		}
	}
	return err
}

func (c *control) offer(name string, take bool) (*v3.Offer, error) {
	var offer *v3.Offer
	choose := func(s *v3.State, now time.Time) (v3.Event, error) {
		if _, ok := s.Policy.Reviewers[name]; !ok {
			return v3.Event{}, fmt.Errorf("unknown reviewer %q", name)
		}
		offer = s.Next(name, now)
		if offer == nil {
			return v3.Event{}, errUnchanged
		}
		// A preview has no receipt and cannot be used as a worker claim.
		if !take {
			offer.Handoff = 0
		}
		return v3.Event{Request: &offer.Request}, nil
	}
	var err error
	if take {
		err = c.write(choose)
	} else {
		c.store.Read(func(s *v3.State) { _, err = choose(s, time.Now().UTC()) })
	}
	if errors.Is(err, errUnchanged) {
		return nil, nil
	}
	return offer, err
}

func (c *control) policy(p v3.Policy) error {
	return c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
		if p.Rules == nil {
			return v3.Event{}, errors.New("policy needs rules, use an explicit [] to remove them")
		}
		p = p.WithCatalog(s.Policy.Reviewers)
		return v3.Event{Policy: &p}, nil
	})
}

// Public read endpoints are explicitly registered. Only the local socket
// exposes handoffs, rule edits, raw event input or long-lived waits.
func (c *control) reads(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/overview", func(w http.ResponseWriter, r *http.Request) {
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) {
			view := overview(s, now)
			if c.intake != nil {
				st := c.intake.Status()
				view.Intake = &st
			}
			return view, nil
		})
	})
	mux.HandleFunc("GET /api/summary", func(w http.ResponseWriter, r *http.Request) {
		repo, pr := target(r)
		var summary string
		var err error
		c.store.Read(func(s *v3.State) { summary, err = report.Summary(s, repo, pr, time.Now().UTC()) })
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, summary)
	})
}

func (c *control) local() http.Handler {
	mux := http.NewServeMux()
	c.reads(mux)
	mux.HandleFunc("GET /api/policy", func(w http.ResponseWriter, r *http.Request) {
		c.readJSON(w, func(s *v3.State, _ time.Time) (any, error) { return s.Policy, nil })
	})
	for _, cmd := range []string{"why", "wait"} {
		mux.HandleFunc("GET /api/"+cmd, func(w http.ResponseWriter, r *http.Request) {
			repo, pr := target(r)
			d, err := c.decision(r.Context(), repo, pr, cmd == "wait")
			respond(w, d, err)
		})
	}
	for _, cmd := range []string{"GET /api/next", "POST /api/take"} {
		mux.HandleFunc(cmd, func(w http.ResponseWriter, r *http.Request) {
			offer, err := c.offer(r.URL.Query().Get("reviewer"), r.Method == http.MethodPost)
			respond(w, offer, err)
		})
	}
	mux.HandleFunc("POST /api/plan", func(w http.ResponseWriter, r *http.Request) {
		var live report.Snapshot
		if !decodeRequest(w, r, &live) {
			return
		}
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) { return report.Plan(s, live, now) })
	})
	mux.HandleFunc("PUT /api/policy", func(w http.ResponseWriter, r *http.Request) {
		var p v3.Policy
		if !decodeRequest(w, r, &p) {
			return
		}
		ack(w, c.policy(p))
	})
	mux.HandleFunc("PUT /api/rule", func(w http.ResponseWriter, r *http.Request) {
		var rule v3.Rule
		if !decodeRequest(w, r, &rule) {
			return
		}
		ack(w, c.rule(rule.ID, &rule))
	})
	mux.HandleFunc("DELETE /api/rule", func(w http.ResponseWriter, r *http.Request) {
		ack(w, c.rule(r.URL.Query().Get("id"), nil))
	})
	mux.HandleFunc("POST /api/event", func(w http.ResponseWriter, r *http.Request) {
		var event v3.Event
		if !decodeRequest(w, r, &event) {
			return
		}
		if !event.At.IsZero() || event.Request != nil || event.Policy != nil || event.Snapshot || event.Invalidate != nil || event.Tick {
			http.Error(w, "event accepts pull, review, resolve or prioritize without an envelope timestamp", http.StatusBadRequest)
			return
		}
		if event.Pull != nil && c.intake != nil && c.intake.Watches(event.Pull.Repo) {
			http.Error(w, "watched pull metadata comes from GitHub", http.StatusBadRequest)
			return
		}
		ack(w, c.write(func(*v3.State, time.Time) (v3.Event, error) { return event, nil }))
	})
	return mux
}

func target(r *http.Request) (string, int) {
	q := r.URL.Query()
	pr, _ := strconv.Atoi(q.Get("pr"))
	return strings.ToLower(q.Get("repo")), pr
}

func decodeRequest(w http.ResponseWriter, r *http.Request, out any) bool {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, v3.MaxRecordSize))
	if err == nil {
		err = v3.Decode(data, out)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

// Encode under the read lock, never hold it across a client write.
func (c *control) readJSON(w http.ResponseWriter, fn func(*v3.State, time.Time) (any, error)) {
	var raw []byte
	var err error
	c.store.Read(func(s *v3.State) {
		var value any
		value, err = fn(s, time.Now().UTC())
		if err == nil {
			raw, err = json.Marshal(value)
		}
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(append(raw, '\n'))
}

func ack(w http.ResponseWriter, err error) { respond(w, map[string]bool{"accepted": err == nil}, err) }

func respond(w http.ResponseWriter, value any, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(value)
}
