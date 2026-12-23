package writer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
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
	store      *journal.Store
	intake     *intake.Scheduler
	host       string // this machine, which every fix runs on
	active     *authority
	commands   prCommands
	reportPace reportPace
	tidyNext   map[string]time.Time     // per PR, when the sender reads its requests again
	fixedNext  map[string]time.Time     // and the threads of its fixes
	mergeNext  map[string]time.Time     // per PR, when the sender looks at its merge again
	reporting  sync.Map                 // PR key while applying or reconciling an action
	branches   map[string]*branchLookup // by repository and branch
	merges     chan personMerge         // for the sender, nil where nothing is sent
	dir        string                   // of the journal, where a fixer has its locks
	mu         sync.Mutex
	changed    chan struct{}
	// refused holds each reviewer's standing dispatch refusal. It is the
	// writer's own knowledge, so it is shown on decisions, never journaled.
	refusedMu sync.Mutex
	refused   map[string]refusal
	// reload applies this journal's own settings to a running native writer.
	reload func()
	// owners lists what an "owner/*" record covers, and adopt asks for it now.
	owners   ownerLister
	adopt    chan struct{}
	process  process
	stopping chan struct{} // closed once it ends, for whoever listens
	allowed  allowedFixes
	// applying keeps an older settings snapshot from replacing a newer one.
	applying sync.Mutex
}

type refusal struct {
	since time.Time
	err   string
}

// refusalPatience is how long a refusal must last before a round stops
// waiting for the reviewer. A throttled request usually goes through by then.
const refusalPatience = 5 * time.Minute

func (c *control) noteDispatch(name string, err error, now time.Time) {
	c.refusedMu.Lock()
	defer c.refusedMu.Unlock()
	if err == nil {
		delete(c.refused, name)
		return
	}
	if c.refused == nil {
		c.refused = map[string]refusal{}
	}
	r, ok := c.refused[name]
	if !ok {
		r.since = now
	}
	r.err = err.Error()
	c.refused[name] = r
}

// refusals is what stops crq from asking, at one moment.
func (c *control) refusals() map[string]refusal {
	c.refusedMu.Lock()
	defer c.refusedMu.Unlock()
	return maps.Clone(c.refused)
}

func newControl(store *journal.Store) *control {
	host, _ := localHost() // without a name it just cannot fix anything
	return &control{store: store, host: host, branches: map[string]*branchLookup{}, changed: make(chan struct{}), stopping: make(chan struct{}), process: process{started: time.Now().UTC()}, adopt: make(chan struct{}, 1), reportPace: defaultReportPace, commands: prCommands{wake: make(chan struct{}, 1)}}
}

type snapshot struct {
	Now            time.Time            `json:"now"`
	Sequence       uint64               `json:"sequence"`
	PolicyRevision uint64               `json:"policy_revision"`
	Jobs           []v3.Decision        `json:"jobs"`
	Pending        []v3.PendingReview   `json:"pending_reviews,omitempty"`
	Commands       []v3.Command         `json:"commands,omitempty"`
	Active         []string             `json:"active,omitempty"`
	Host           string               `json:"host"`            // this machine, as fixes name it
	Fixes          []string             `json:"fixes,omitempty"` // repositories that may be fixed unattended
	Policy         v3.Policy            `json:"policy"`
	Usage          map[string]int64     `json:"usage"`
	Until          map[string]time.Time `json:"until"`
	Intake         *intake.Status       `json:"intake,omitempty"`
}

func overview(s *v3.State, now time.Time) snapshot {
	return snapshot{Now: now, Sequence: s.Seq, PolicyRevision: s.PolicyRevision, Jobs: s.Decisions(now), Pending: s.PendingReviews(), Commands: s.Commands(), Policy: s.Policy, Usage: s.Usage, Until: s.Until}
}

// localHost is how this machine names itself in fix claims.
func localHost() (string, error) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "", errors.New("cannot identify this machine by its hostname")
	}
	return strings.ToLower(host), nil
}

// explain adds everything a person wants to know about a decision.
func (c *control) explain(s *v3.State, d *v3.Decision, now time.Time) {
	c.explainWith(s, d, now, c.refusals())
}

func (c *control) explainWith(s *v3.State, d *v3.Decision, now time.Time, refused map[string]refusal) {
	c.statusWith(s, d, refused)
	c.noteMerge(s, d, now)
	if d.Pull.PR != 0 && !d.Pull.Closed {
		turn := s.Turn(*d, now)
		d.Whose = &turn
	}
}

// dispatchStatus adds what the journal does not know. Fixes are claimed over
// the private socket, so they always run on this machine.
func (c *control) dispatchStatus(s *v3.State, d *v3.Decision) { c.statusWith(s, d, c.refusals()) }

func (c *control) statusWith(s *v3.State, d *v3.Decision, refused map[string]refusal) {
	showRefusals(d, refused)
	if s.FixesUnattended(d.Pull.Repo) {
		d.AutofixHost = c.host
	} else if d.Action == "fix" && d.AutofixBlocked == "" {
		d.AutofixBlocked = "unattended fixing is off for this repository, see crq repos add --autofix"
	}
	if w := d.Work; w != nil && w.Host != d.AutofixHost {
		w.MayStart = false
	}
	if f := c.fixerStatus(); f != nil && d.FixPlan != nil && f.MaxAttempts < d.FixPlan.Attempts {
		d.FixPlan.Attempts = f.MaxAttempts // the page shows this one as a problem
		if why := d.FixPlan.GaveUp(); why != "" {
			d.AutofixBlocked = why
		}
	}
}

// showRefusals marks reviewers this writer could not ask, and blocks a
// round whose required reviewer has been refused for refusalPatience.
func showRefusals(d *v3.Decision, all map[string]refusal) {
	for i := range d.Reviewers {
		r := &d.Reviewers[i]
		refused, ok := all[r.Name]
		if !ok || r.Status != "ready" {
			continue
		}
		r.Status, r.Reason = "not_asked", "not asked: "+refused.err
		if r.Mode != "required" || d.Action != "review" && d.Action != "wait" {
			continue
		}
		if end := refused.since.Add(refusalPatience); time.Now().Before(end) {
			if d.RecheckAt == nil || end.Before(*d.RecheckAt) {
				d.RecheckAt = &end // wake a waiting agent when the patience runs out
			}
			continue
		}
		d.Action, d.Reason, d.Blame = "blocked", r.Name+" cannot be asked: "+refused.err, v3.Blame{Reviewer: r.Name}
	}
}

var errUnchanged = errors.New("already current")

func (c *control) write(fn func(*v3.State, time.Time) (v3.Event, error)) error {
	_, err := c.commit(fn)
	return err
}

func (c *control) commit(fn func(*v3.State, time.Time) (v3.Event, error)) (uint64, error) {
	return c.commitAndRead(fn, nil)
}

func (c *control) commitAndRead(fn func(*v3.State, time.Time) (v3.Event, error), read func(*v3.State)) (uint64, error) {
	seq, err := c.store.UpdateAndRead(fn, read)
	if err == nil {
		c.mu.Lock()
		close(c.changed)
		c.changed = make(chan struct{})
		c.mu.Unlock()
	}
	return seq, err
}

// Register before reading. A write between these two operations must be
// visible in the snapshot or close our channel. A deadline wakes the client
// even if the last agent disconnected hours earlier.
func (c *control) decision(ctx context.Context, repo string, pr int, wait bool) (v3.Decision, error) {
	for {
		c.mu.Lock()
		change := c.changed
		c.mu.Unlock()
		d, err := c.current(repo, pr)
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

func (c *control) current(repo string, pr int) (d v3.Decision, err error) {
	c.store.Read(func(s *v3.State) {
		d, err = s.Why(repo, pr, time.Now().UTC())
		c.explain(s, &d, time.Now().UTC())
	})
	return d, err
}

func (c *control) offer(name string, take bool, id string) (*v3.Receipt, error) {
	if id != "" && !take {
		return nil, errors.New("only take accepts a request id")
	}
	var offer *v3.Offer
	var prior *v3.Receipt
	choose := func(s *v3.State, now time.Time) (v3.Event, error) {
		if _, ok := s.Policy.Reviewers[name]; !ok {
			return v3.Event{}, fmt.Errorf("unknown reviewer %q", name)
		}
		if old, ok := s.Receipt(id); ok {
			if old.Reviewer != name {
				return v3.Event{}, errors.New("request id already used for another reviewer")
			}
			old.Replayed = true
			prior = &old
			return v3.Event{}, errUnchanged
		}
		offer = s.Next(name, now)
		if offer == nil {
			return v3.Event{}, errUnchanged
		}
		return v3.Event{Request: &offer.Request, RequestID: id}, nil
	}
	var receipt uint64
	var err error
	if take {
		receipt, err = c.commit(choose)
	} else {
		c.store.Read(func(s *v3.State) { _, err = choose(s, time.Now().UTC()) })
	}
	if errors.Is(err, errUnchanged) {
		return prior, nil
	}
	if err != nil {
		return nil, err
	}
	return &v3.Receipt{Offer: *offer, Handoff: receipt}, nil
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
	c.boardRoutes(mux)
	mux.HandleFunc("GET /api/log/{receipt}", c.serveLog)
	c.historyRoutes(mux)
	c.systemRoutes(mux)
	mux.HandleFunc("GET /api/overview", func(w http.ResponseWriter, r *http.Request) {
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) {
			view := overview(s, now)
			view.Host = c.host
			if c.active != nil {
				for _, r := range s.Repos() {
					view.Active = append(view.Active, r.Repo)
					if s.FixesUnattended(r.Repo) {
						view.Fixes = append(view.Fixes, r.Repo)
					}
				}
			}
			for i := range view.Jobs {
				d := &view.Jobs[i]
				c.explain(s, d, now)
				if d.RestackOnto != nil {
					if plan, err := s.PlanStack(d.Pull.Target, now); err == nil && plan.Host == c.host {
						d.StackPlan = &plan
					}
				}
				if d.AutofixHost != "" && d.Action == "fix" && d.AutofixBlocked == "" {
					if err := proposalSources(s, *d); err != nil {
						d.ProposalBlocked = err.Error()
					}
				}
			}
			if c.intake != nil {
				st := c.intake.ReviewerStatus(s.Policy, now)
				view.Intake = &st
			}
			return view, nil
		})
	})
	mux.HandleFunc("GET /api/summary", func(w http.ResponseWriter, r *http.Request) {
		repo, pr := target(r)
		var summary string
		var err error
		c.store.Read(func(s *v3.State) { summary, err = report.Summary(s, repo, pr, time.Now().UTC(), c.reportPace.behalf) })
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, summary)
	})
}

func (c *control) local() http.Handler { return c.currentNames(c.localRoutes()) }

func (c *control) localRoutes() *http.ServeMux {
	mux := http.NewServeMux()
	c.registerV2Reconciliation(mux)
	c.reads(mux)
	c.agentRoutes(mux)
	c.reportRoutes(mux)
	c.stackRoutes(mux)
	c.settingsRoutes(mux)
	c.steeringRoutes(mux)
	c.actionRoutes(mux)
	mux.HandleFunc("POST /api/reviewer", func(w http.ResponseWriter, r *http.Request) {
		var req reviewerIntent
		if !decodeRequest(w, r, &req) {
			return
		}
		reply, err := c.reviewerGrant(r.Context(), req)
		respond(w, reply, err)
	})
	mux.HandleFunc("GET /api/suggestions", func(w http.ResponseWriter, r *http.Request) {
		repo := strings.ToLower(r.URL.Query().Get("repo"))
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) {
			if c.intake == nil {
				return nil, errors.New("reviewer suggestions need watched repositories")
			}
			repos := c.intake.ReviewerStatus(s.Policy, now).Repositories
			if repo != "" {
				coverage, ok := repos[repo]
				if !ok {
					return nil, errors.New("repository is not watched")
				}
				repos = map[string]intake.Coverage{repo: coverage}
			}
			return repos, nil
		})
	})
	mux.HandleFunc("GET /api/policy", func(w http.ResponseWriter, r *http.Request) {
		c.readJSON(w, func(s *v3.State, _ time.Time) (any, error) { return s.Policy, nil })
	})
	for _, cmd := range []string{"why", "wait"} {
		mux.HandleFunc("GET /api/"+cmd, func(w http.ResponseWriter, r *http.Request) {
			repo, pr := target(r)
			d, err := c.decision(r.Context(), repo, pr, cmd == "wait")
			if errors.Is(err, context.Canceled) {
				http.Error(w, "writer shutting down", http.StatusServiceUnavailable)
				return
			}
			respond(w, d, err)
		})
	}
	for _, cmd := range []string{"GET /api/next", "POST /api/take"} {
		mux.HandleFunc(cmd, func(w http.ResponseWriter, r *http.Request) {
			offer, err := c.offer(r.URL.Query().Get("reviewer"), r.Method == http.MethodPost, r.URL.Query().Get("id"))
			respond(w, offer, err)
		})
	}
	mux.HandleFunc("POST /api/plan", func(w http.ResponseWriter, r *http.Request) {
		var live report.Snapshot
		if !decodeRequest(w, r, &live) {
			return
		}
		live.Behalf = c.reportPace.behalf
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) { return report.Plan(s, live, now) })
	})
	mux.HandleFunc("PUT /api/policy", func(w http.ResponseWriter, r *http.Request) {
		var p v3.Policy
		if !decodeRequest(w, r, &p) {
			return
		}
		ack(w, c.policy(p))
	})
	mux.HandleFunc("POST /api/rule/preview", func(w http.ResponseWriter, r *http.Request) {
		var rule v3.Rule
		if !decodeRequest(w, r, &rule) {
			return
		}
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) { return previewRule(s, now, rule) })
	})
	mux.HandleFunc("POST /api/event", func(w http.ResponseWriter, r *http.Request) {
		var event v3.Event
		if !decodeRequest(w, r, &event) {
			return
		}
		if event.Import != nil || event.Reserve != nil || event.Delivery != nil || event.Tidy != nil || event.Fixed != nil || event.Report != nil || event.Reported != nil || event.ChangeText != nil || event.Merge != nil ||
			event.Version != 0 || !event.At.IsZero() || event.Request != nil || event.RequestID != "" || event.Policy != nil || event.RuleEdit != nil || event.Outage != nil ||
			event.Repo != nil || event.Rename != nil || event.ReviewerEdit != nil || event.Filters != nil ||
			event.Batch != nil || event.Ask != nil || event.Snapshot || event.Invalidate != nil || event.PRCommand != nil || event.Work != nil || event.Propagation != nil || event.Tick {
			http.Error(w, "event accepts pull, review, resolve, hold or prioritize without an envelope timestamp", http.StatusBadRequest)
			return
		}
		ack(w, c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
			// A dropped watch must not let a manual update reopen a closed
			// GitHub job or supply a verdict that survives the next refresh.
			watched := func(t v3.Target) bool {
				j := s.Jobs[t.Key()]
				return j != nil && j.HasSnapshot() || c.intake != nil && c.intake.Watches(t.Repo)
			}
			if event.Pull != nil && watched(event.Pull.Target) {
				return v3.Event{}, errors.New("watched pull metadata comes from GitHub, check --watch")
			}
			if event.Review != nil && event.Review.Handoff == 0 && watched(event.Review.Target) {
				return v3.Event{}, errors.New("a watched job requires a worker receipt or an authenticated observation")
			}
			if err := checkV2Hold(s, event.Hold); err != nil {
				return v3.Event{}, err
			}
			return event, nil
		}))
	})
	mux.HandleFunc("POST /api/refresh", func(w http.ResponseWriter, r *http.Request) {
		repo, pr := target(r)
		if c.intake == nil || !c.intake.Watches(repo) || pr <= 0 {
			http.Error(w, "refresh requires a watched repository and a positive PR number", http.StatusBadRequest)
			return
		}
		if err := c.intake.RefreshOnce(r.Context(), repo, pr); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		d, err := c.current(repo, pr)
		respond(w, d, err)
	})
	mux.HandleFunc("POST /api/work", func(w http.ResponseWriter, r *http.Request) {
		var e workRequest
		if !decodeRequest(w, r, &e) {
			return
		}
		d, err := c.work(r.Context(), e)
		if errors.Is(err, context.Canceled) { // before anything was recorded
			http.Error(w, "writer shutting down", http.StatusServiceUnavailable)
			return
		}
		d.Advice = v3.Advice{}
		respond(w, d, err)
	})
	return mux
}

// currentNames answers questions about a repository's former name with what
// it is called now.
func (c *control) currentNames(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Has("repo") {
			c.store.Read(func(s *v3.State) { q.Set("repo", s.CurrentRepo(strings.ToLower(q.Get("repo")))) })
			u := *r.URL
			u.RawQuery = q.Encode()
			r = r.Clone(r.Context())
			r.URL = &u
		}
		next.ServeHTTP(w, r)
	})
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
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(append(raw, '\n'))
}

// codeHeader tells a page what it can do about a refusal. A person at the
// command line reads the sentence.
const codeHeader = "X-CRQ-Code"

var errUnknown = errors.New("crq does not know this pull request")

// refusedAction says what a page can do about it.
type refusedAction struct {
	status int
	code   string
	error
}

func (r *refusedAction) Unwrap() error { return r.error }

// notNow refuses what was possible or will be, but is not at the moment.
func notNow(err error) error {
	var known *refusedAction
	if errors.As(err, &known) || errors.Is(err, v3.ErrSending) || errors.Is(err, errUnknown) {
		return err
	}
	return &refusedAction{http.StatusConflict, "not_now", err}
}

// unread refuses because GitHub did not answer.
func unread(err error) error { return &refusedAction{http.StatusServiceUnavailable, "github", err} }

func fail(w http.ResponseWriter, err error) {
	status, code := http.StatusBadRequest, ""
	var known *refusedAction
	switch {
	case errors.As(err, &known):
		status, code = known.status, known.code
	case errors.Is(err, errUnknown):
		status, code = http.StatusNotFound, "unknown"
	case errors.Is(err, errChanged):
		status, code = http.StatusConflict, "changed"
	case errors.Is(err, v3.ErrSending):
		status, code = http.StatusConflict, "sending"
	}
	if code != "" {
		w.Header().Set(codeHeader, code)
	}
	http.Error(w, err.Error(), status)
}

func ack(w http.ResponseWriter, err error) { respond(w, map[string]bool{"accepted": err == nil}, err) }

func respond(w http.ResponseWriter, value any, err error) {
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	writeJSON(w, value)
}

func writeJSON(w io.Writer, value any) { json.NewEncoder(w).Encode(value) }
