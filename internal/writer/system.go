package writer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// systemView is how crq itself is doing. What only a person's own shell can
// tell, such as another crq in its PATH, is in crq doctor.
type systemView struct {
	Now      time.Time     `json:"now"`
	Version  string        `json:"version"`
	Host     string        `json:"host"`
	Started  time.Time     `json:"started"`
	Checks   []checkup     `json:"checks"`
	GitHub   githubView    `json:"github"`
	Journal  journalView   `json:"journal"`
	Machines []machineView `json:"machines"`
	Tools    []toolView    `json:"tools"`
	Fixer    fixerView     `json:"fixer"`
	Sessions []sessionView `json:"sessions"`
}

type checkup struct {
	ID     string   `json:"id"`
	Label  string   `json:"label"`
	State  string   `json:"state"` // ok, warn or bad
	Detail string   `json:"detail"`
	Fix    []string `json:"fix,omitempty"` // commands
}

type githubView struct {
	Allowances  []allowanceView `json:"allowances"`
	PausedUntil time.Time       `json:"paused_until,omitzero"`
	Requests    requestsView    `json:"requests"`
	Reads       readsView       `json:"reads"`
}

type allowanceView struct {
	Name      string    `json:"name"`
	Limit     int       `json:"limit"`
	Remaining int       `json:"remaining"`
	Resets    time.Time `json:"resets"`
}

type requestsView struct {
	Window     string     `json:"window"`
	Total      int        `json:"total"`
	ByCaller   []countRow `json:"by_caller"`
	ByEndpoint []countRow `json:"by_endpoint"`
}

type countRow struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type readsView struct {
	NextSweep time.Time    `json:"next_sweep,omitzero"`
	Waiting   int          `json:"waiting"`
	Failed    []failedRead `json:"failed"`
	Unlisted  []failedRead `json:"unlisted"`
}

type failedRead struct {
	Key    string `json:"key,omitempty"`
	Repo   string `json:"repo,omitempty"`
	Reason string `json:"reason"`
}

type journalView struct {
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	Limit    int64  `json:"limit_bytes"`
	Revision uint64 `json:"revision"`
}

type machineView struct {
	Name    string    `json:"name"`
	Roles   []string  `json:"roles"` // serve, fixer, agents or commands
	Here    bool      `json:"here"`
	Seen    time.Time `json:"seen"`
	Version string    `json:"version,omitempty"`
}

type toolView struct {
	Name     string   `json:"name"`
	Purpose  string   `json:"purpose"`
	Required bool     `json:"required"`
	Found    bool     `json:"found"`
	Path     string   `json:"path,omitempty"`
	Version  string   `json:"version,omitempty"`
	Fix      []string `json:"fix,omitempty"`
}

type fixerView struct {
	Running      bool           `json:"running"`
	Machine      string         `json:"machine,omitempty"`
	Since        time.Time      `json:"since,omitzero"`
	Repositories []string       `json:"repositories"` // that it may fix
	Models       []fixerModel   `json:"models"`
	MaxAttempts  int            `json:"max_attempts,omitempty"`
	Problems     []fixerProblem `json:"problems"`
}

type sessionView struct {
	Key     string    `json:"key"`
	Title   string    `json:"title"`
	Receipt uint64    `json:"receipt"`
	Machine string    `json:"machine"`
	Runner  string    `json:"runner"`
	Phase   string    `json:"phase"`
	Since   time.Time `json:"since,omitzero"`
	Seen    time.Time `json:"seen"`
	Thread  string    `json:"thread,omitempty"`
	Log     bool      `json:"log,omitempty"`
}

// githubAccount is what the GitHub client knows about itself.
type githubAccount interface {
	CheckWrites() error
	Login(context.Context) (string, error)
	Requests(time.Duration) gh.RequestReport
}

// process is what this program knows of itself. What it has to look up is looked
// up beside the requests, which only read what is known.
type process struct {
	version string
	started time.Time
	account githubAccount

	mu     sync.Mutex
	login  *string // nil until GitHub has said
	silent bool    // it did not answer the last time
	tools  []toolView
	found  map[string]*foundRepos
}

const runFixer = "crq fixer --fleet ~/.config/crq/fixer-fleet.json"

func (c *control) systemRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/system", func(w http.ResponseWriter, r *http.Request) {
		size, limit := c.store.Size()
		var report gh.RequestReport
		if c.process.account != nil {
			report = c.process.account.Requests(time.Hour)
		}
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) {
			view := c.system(s, now, report)
			view.Journal.Bytes, view.Journal.Limit = size, limit
			return view, nil
		})
	})
	mux.HandleFunc("GET /api/discover", c.discover)
	mux.HandleFunc("GET /api/events", c.listen)
}

// follow keeps what has to be looked up current, until ctx ends.
func (p *process) follow(ctx context.Context) {
	for {
		wait := 10 * time.Minute
		if !p.look(ctx) {
			wait = time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// look asks GitHub who crq is, once, and finds the programs the service itself
// runs. It has a small PATH of its own, so it cannot tell what is missing in
// anybody's shell.
func (p *process) look(ctx context.Context) (known bool) {
	if p.account == nil {
		return true
	}
	ctx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	tool := toolView{Name: "gh", Purpose: "signs crq in to GitHub", Required: cmp.Or(os.Getenv("GITHUB_TOKEN"), os.Getenv("GH_TOKEN")) == ""}
	if path, err := exec.LookPath("gh"); err == nil {
		tool.Found, tool.Path = true, path
		cmd := exec.CommandContext(ctx, path, "--version")
		cmd.WaitDelay = time.Second // whatever it leaves behind
		if out, err := cmd.Output(); err == nil {
			if words := strings.Fields(string(out)); len(words) > 2 {
				tool.Version = words[2]
			}
		}
	} else if tool.Required {
		tool.Fix = []string{"crq serve install"} // which writes the PATH of the service again
	}
	p.mu.Lock()
	p.tools = []toolView{tool}
	known = p.login != nil
	p.mu.Unlock()
	if known {
		return true
	}
	login, err := p.account.Login(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.silent = err != nil; err == nil {
		p.login = &login
	}
	return err == nil
}

func (p *process) signedIn() checkup {
	out := checkup{ID: "github_login", Label: "GitHub", State: "ok"}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.account == nil || p.account.CheckWrites() != nil:
		out.State, out.Detail, out.Fix = "bad", "crq has no credential of its own", []string{"gh auth login"}
	case p.silent:
		out.State, out.Detail = "warn", "GitHub does not answer who crq is signed in as"
	case p.login == nil: // it was only just asked
		out.State, out.Detail = "warn", "not checked yet"
	case *p.login == "":
		out.State, out.Detail, out.Fix = "warn", "GitHub does not say as whom, so the token may not be valid", []string{"gh auth status"}
	default:
		out.Detail = "signed in as " + *p.login
	}
	return out
}

func (c *control) system(s *v3.State, now time.Time, report gh.RequestReport) systemView {
	view := systemView{Now: now, Version: c.process.version, Host: c.host, Started: c.process.started, Tools: []toolView{},
		Machines: []machineView{}, Sessions: []sessionView{}, Fixer: c.fixer(s),
		GitHub: githubView{Allowances: []allowanceView{}, Requests: requestsView{ByCaller: []countRow{}, ByEndpoint: []countRow{}}, Reads: readsView{Failed: []failedRead{}, Unlisted: []failedRead{}}}}
	view.Journal = journalView{Path: c.dir, Revision: s.Seq}
	c.process.mu.Lock()
	view.Tools = append(view.Tools, c.process.tools...)
	c.process.mu.Unlock()
	view.GitHub.Requests.Window, view.GitHub.Requests.Total = report.Window, report.Counted
	callers, endpoints := map[string]int{}, map[string]int{}
	for _, row := range report.Rows {
		callers[row.Caller] += row.Counted
		endpoints[row.Route] += row.Counted
	}
	view.GitHub.Requests.ByCaller, view.GitHub.Requests.ByEndpoint = most(callers, 10), most(endpoints, 10)
	for _, q := range report.Quota {
		view.GitHub.Allowances = append(view.GitHub.Allowances, allowanceView{q.Resource, q.Limit, q.Remaining, q.Reset})
	}
	view.Checks = []checkup{c.process.signedIn(), c.reading(s, &view.GitHub), c.fixing(view.Fixer)}
	view.Machines = c.machines(s, now, report, view.Fixer)
	for _, key := range s.Keys() {
		j := s.Jobs[key]
		if w := j.Work; w != nil && !w.Acknowledged && v3.AutomatedRunner(w.Runner) {
			view.Sessions = append(view.Sessions, sessionView{Key: key, Title: j.Pull.Title, Receipt: w.Receipt, Machine: w.Host, Runner: w.Runner,
				Phase: w.Phase, Since: w.Claimed, Seen: w.Updated, Thread: w.ThreadID, Log: c.hasLog(w.Receipt)})
		}
	}
	return view
}

func most(counts map[string]int, limit int) []countRow {
	out := []countRow{}
	for _, name := range slices.Sorted(maps.Keys(counts)) {
		if counts[name] > 0 {
			out = append(out, countRow{name, counts[name]})
		}
	}
	slices.SortStableFunc(out, func(a, b countRow) int { return b.Count - a.Count })
	return out[:min(limit, len(out))]
}

// reading is ok only once every repository was listed, and every open pull
// request read again, since this process started.
func (c *control) reading(s *v3.State, view *githubView) checkup {
	out := checkup{ID: "github_reads", Label: "Reading pull requests", State: "ok", Detail: "up to date"}
	if c.intake == nil {
		out.State, out.Detail = "bad", "nothing is read here"
		return out
	}
	st := c.intake.Status()
	view.PausedUntil = st.BlockedUntil
	unread := 0
	for _, j := range s.Jobs {
		if j.Unverified && !j.Pull.Closed && s.Owns(j.Pull.Repo) && j.Updated.Before(c.process.started) {
			unread++
		}
	}
	unlisted := false
	for _, repo := range st.Repositories {
		unlisted = unlisted || repo.ScannedAt.IsZero()
	}
	if pending := st.WebhookPending + st.PollPending; st.Sweeps < 2 {
		unread = max(unread, pending) // also the ones the first listing found
	} else {
		view.Reads.Waiting = pending
	}
	view.Reads.NextSweep, view.Reads.Waiting = st.NextSweep, max(unread, view.Reads.Waiting)
	for _, key := range slices.Sorted(maps.Keys(st.ReadFailures)) {
		view.Reads.Failed = append(view.Reads.Failed, failedRead{Key: key, Reason: st.ReadFailures[key]})
	}
	for _, repo := range slices.Sorted(maps.Keys(st.Repositories)) {
		if issue := st.Repositories[repo].Issue; issue != "" {
			view.Reads.Unlisted = append(view.Reads.Unlisted, failedRead{Repo: repo, Reason: issue})
		}
	}
	failed := len(view.Reads.Failed) + len(view.Reads.Unlisted)
	switch {
	case !st.BlockedUntil.IsZero():
		out.State, out.Detail = "bad", "paused: "+cmp.Or(st.BlockedBy, "the allowance is used up")
	case failed > 0:
		out.State, out.Detail = "warn", fmt.Sprintf("%d could not be read, and crq tries again", failed)
	case unread == 1:
		out.State, out.Detail = "warn", "reading 1 pull request"
	case unread > 1:
		out.State, out.Detail = "warn", fmt.Sprintf("reading %d pull requests", unread)
	case unlisted:
		out.State, out.Detail = "warn", "not checked yet"
	case view.Reads.Waiting > 0:
		out.Detail = fmt.Sprintf("%d waiting", view.Reads.Waiting)
	}
	return out
}

// fixer says whether anybody on this machine fixes what may be fixed unattended.
func (c *control) fixer(s *v3.State) fixerView {
	allowed := c.fixerStatus()
	out := fixerView{Repositories: []string{}, Models: []fixerModel{}, Problems: allowed.problems(s)}
	if allowed != nil {
		out.Machine, out.Models, out.MaxAttempts = allowed.Machine, append(out.Models, allowed.Models...), allowed.MaxAttempts
	}
	for _, r := range s.Repos() {
		if s.FixesUnattended(r.Repo) {
			out.Repositories = append(out.Repositories, r.Repo)
			out.Running = out.Running || c.fixerRuns(r.Repo)
		}
	}
	if allowed != nil && errors.Is(checkFixerLock(fleetLock(c.dir)), errHasFixer) {
		out.Running, out.Since = true, allowed.Since
	}
	return out
}

func (c *control) fixing(f fixerView) checkup {
	out := checkup{ID: "fixer", Label: "Fixer", State: "ok", Detail: "running"}
	switch {
	case len(f.Repositories) == 0:
		out.Detail = "no repository may be fixed unattended"
	case !f.Running:
		out.State, out.Detail, out.Fix = "warn", "no fixer runs on this machine", []string{runFixer}
	case len(f.Problems) > 0:
		out.State, out.Detail = "warn", "running, but not everything can be fixed"
	}
	return out
}

// machines lists where crq was used from lately. Another machine shows by what
// it asked GitHub through this one, and by its agents' claims.
func (c *control) machines(s *v3.State, now time.Time, report gh.RequestReport, f fixerView) []machineView {
	here := &machineView{Name: c.host, Roles: []string{"serve"}, Here: true, Seen: now, Version: c.process.version}
	if f.Running {
		here.Roles = append(here.Roles, "fixer")
	}
	all := map[string]*machineView{c.host: here}
	saw := func(name, role string, at time.Time) {
		if name = strings.ToLower(name); name == "" || at.IsZero() || now.Sub(at) > 7*24*time.Hour {
			return
		}
		m := all[name]
		if m == nil {
			m = &machineView{Name: name, Roles: []string{}}
			all[name] = m
		}
		if !slices.Contains(m.Roles, role) {
			m.Roles = append(m.Roles, role)
		}
		if at.After(m.Seen) {
			m.Seen = at
		}
	}
	for _, j := range s.Jobs {
		if w := j.Work; w != nil && w.Runner == "manual" {
			saw(w.Machine, "agents", w.Updated)
		}
	}
	for _, row := range report.Rows {
		// The service itself is crq@, by the name in its settings.
		if name, host, named := strings.Cut(row.Caller, "@"); named && name != "crq" && !strings.EqualFold(host, c.host) {
			saw(host, "commands", row.Seen)
		}
	}
	out := []machineView{*here}
	for _, name := range slices.Sorted(maps.Keys(all)) {
		if name != c.host {
			out = append(out, *all[name])
		}
	}
	return out
}

// foundRepos is the last listing of one owner, and the last try, which can still
// be on its way or have failed. It costs several reads of GitHub, and
// repositories do not appear often.
type foundRepos struct {
	repos []gh.Repo
	at    time.Time

	done  chan struct{}
	tried time.Time
	err   error
}

func (f *foundRepos) running() bool {
	select {
	case <-f.done:
		return false
	default:
		return true
	}
}

const (
	discoverKept    = 10 * time.Minute
	discoverAgain   = 30 * time.Second // for a page that wants it fresh, or after a failure
	discoverPatient = 10 * time.Second // the listing itself may take longer, for the next page
	discoverLimit   = 1000
)

type discoverView struct {
	Owners       []string    `json:"owners"`
	Repositories []foundView `json:"repositories"`
	Truncated    bool        `json:"truncated"`
}

type foundView struct {
	Repo     string    `json:"repo"`
	Private  bool      `json:"private"`
	Archived bool      `json:"archived"`
	Fork     bool      `json:"fork"`
	Open     int       `json:"open"`
	Pushed   time.Time `json:"pushed,omitzero"`
	Language string    `json:"language,omitempty"`
	State    string    `json:"state"` // new, reviewed or removed
}

// discover lists an owner's repositories on GitHub, for adding one.
func (c *control) discover(w http.ResponseWriter, r *http.Request) {
	// It spends GitHub's allowance, so another site must not be able to ask for
	// it, not even with an image.
	if r.Header.Get("X-CRQ-Dashboard") != "1" {
		fail(w, &refusedAction{http.StatusForbidden, "not_allowed", errors.New("a page has to say that it is one, see docs/v3-dashboard-api.md")})
		return
	}
	view := discoverView{Owners: []string{}, Repositories: []foundView{}}
	c.store.Read(func(s *v3.State) {
		for _, repo := range s.Repos() {
			if owner, _, _ := strings.Cut(repo.Repo, "/"); !slices.Contains(view.Owners, owner) {
				view.Owners = append(view.Owners, owner)
			}
		}
	})
	owner := strings.ToLower(r.URL.Query().Get("owner"))
	if owner == "" && len(view.Owners) > 0 {
		owner = view.Owners[0]
	}
	if owner == "" || !v3.ValidRepo(owner+"/x") || c.owners == nil {
		fail(w, errors.New("name the owner whose repositories to list"))
		return
	}
	ctx, stop := context.WithTimeout(r.Context(), discoverPatient)
	defer stop()
	repos, err := c.process.reposOf(ctx, c.owners, owner, r.URL.Query().Has("fresh"))
	if err != nil {
		fail(w, unread(errors.New("GitHub did not list the repositories of "+owner)))
		return
	}
	if view.Truncated = len(repos) > discoverLimit; view.Truncated {
		repos = repos[:discoverLimit]
	}
	c.store.Read(func(s *v3.State) {
		for _, repo := range repos {
			row := foundView{Repo: strings.ToLower(repo.FullName), Private: repo.Private, Archived: repo.Archived, Fork: repo.Fork,
				Open: repo.OpenIssues, Pushed: repo.PushedAt, Language: repo.Language, State: "new"}
			if record, known := s.RepoRecord(row.Repo); known {
				if row.State = "reviewed"; record.Removed {
					row.State = "removed"
				}
			}
			view.Repositories = append(view.Repositories, row)
		}
	})
	w.Header().Set("Content-Type", "application/json")
	writeJSON(w, view)
}

func (p *process) reposOf(ctx context.Context, client ownerLister, owner string, fresh bool) ([]gh.Repo, error) {
	p.mu.Lock()
	list := p.found[owner]
	if list == nil || !list.running() && time.Since(list.tried) > discoverAgain && (fresh || list.err != nil || time.Since(list.at) > discoverKept) {
		maps.DeleteFunc(p.found, func(_ string, f *foundRepos) bool { return !f.running() && time.Since(f.tried) > discoverKept })
		next := &foundRepos{done: make(chan struct{})}
		if list != nil {
			next.repos, next.at = list.repos, list.at
		}
		if p.found == nil {
			p.found = map[string]*foundRepos{}
		}
		p.found[owner], list = next, next
		go func() {
			ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer stop()
			defer close(next.done)
			repos, err := client.ListOwnerRepos(ctx, owner, discoverLimit+1)
			next.tried, next.err = time.Now(), err
			if err == nil {
				next.repos, next.at = repos, next.tried
			}
		}()
	}
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-list.done:
	}
	if list.err != nil && (fresh || time.Since(list.at) > discoverKept) {
		return nil, list.err
	}
	return list.repos, nil
}

const (
	eventPace      = 300 * time.Millisecond // a burst of records is one event
	eventHeartbeat = 25 * time.Second
	eventPatience  = 10 * time.Second // for a client that does not read
)

// listen tells a page that something changed, for as long as it listens.
func (c *control) listen(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodHead {
		return
	}
	if r.ContentLength != 0 { // it would hold up the first event
		fail(w, errors.New("this request has no body"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	out := http.NewResponseController(w)
	_ = out.SetReadDeadline(time.Time{}) // it stays open longer than any other request
	say := func(text string) bool {
		_ = out.SetWriteDeadline(time.Now().Add(eventPatience))
		_, err := io.WriteString(w, text)
		return err == nil && out.Flush() == nil
	}
	heartbeat := time.NewTicker(eventHeartbeat)
	defer heartbeat.Stop()
	var last uint64
	for first := true; ; first = false {
		c.mu.Lock()
		change := c.changed
		c.mu.Unlock()
		var revision, settings uint64
		c.store.Read(func(s *v3.State) { revision, settings = s.Seq, s.SettingsRevision() })
		// A change can be in this read already, and still announce itself.
		if (first || revision != last) && !say(fmt.Sprintf("event: change\ndata: {\"revision\":%d,\"settings_revision\":%d}\n\n", revision, settings)) {
			return
		}
		last = revision
		for waiting := true; waiting; {
			select {
			case <-r.Context().Done():
				return
			case <-c.stopping:
				return
			case <-heartbeat.C:
				if !say(": still here\n\n") {
					return
				}
			case <-change:
				waiting = false
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-c.stopping:
			return
		case <-time.After(eventPace):
		}
	}
}
