package writer

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/gh/summary"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/dashboard"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

// Options are how often the writer looks at GitHub, and what only this machine
// knows. What it may do there is in the journal.
type Options struct {
	WebhookSecret string // empty accepts no webhooks
	Version       string // of crq, for people
	OnBehalfOf    string // named beside a model in reports, empty names nobody
	takeOver      bool
	intake        intake.Config
}

// TakesOver reports the option for a journal that was moved here.
func (o Options) TakesOver() bool { return o.takeOver }

func (o *Options) Register(fs *flag.FlagSet) {
	fs.BoolVar(&o.takeOver, "take-over", false, "act with a moved or restored journal, once its original is gone")
	fs.DurationVar(&o.intake.SweepInterval, "sweep", 5*time.Minute, "fallback discovery interval")
	fs.IntVar(&o.intake.WebhookPerHour, "webhook-budget", 240, "maximum webhook observations per hour")
	fs.IntVar(&o.intake.PollPerHour, "poll-budget", 300, "maximum fallback observations per hour")
}

// Writer is an open journal with its private control socket. Nothing else
// can write to either until it is closed.
type Writer struct {
	c     *control
	store *journal.Store
	local net.Listener
}

// Claim makes dir the place its new journal acts from. A writer refuses one
// that was used before and never claimed, because it could be a copy.
func Claim(dir string) error { return claimDirectory(dir, false, false) }

func (w *Writer) Close() error {
	return errors.Join(w.local.Close(), w.store.Close())
}

// Run reviews until ctx ends.
func (w *Writer) Run(ctx context.Context) error { return w.c.run(ctx, w.local, nil) }

// Dashboard serves the read-only pages and accepts signed webhooks. The
// caller decides which hosts it answers to.
func (w *Writer) Dashboard() http.Handler { return w.c.pages() }

// Open starts the journal in dir, which owns its settings, with this process's
// GitHub client.
func Open(ctx context.Context, dir string, o Options, client *gh.GitHub) (_ *Writer, err error) {
	opts := o.intake
	if opts.SweepInterval <= 0 || opts.WebhookPerHour <= 0 || opts.PollPerHour <= 0 {
		return nil, errors.New("serve requires a positive sweep interval and budgets")
	}
	store, err := journal.Open(dir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			store.Close()
		}
	}()
	c := newControl(store)
	if o.OnBehalfOf != "" && !summary.PersonName(o.OnBehalfOf) {
		fmt.Fprintln(os.Stderr, "crq: CRQ_ON_BEHALF_OF is not a plain name, so reports name nobody")
	} else {
		c.reportPace.behalf = o.OnBehalfOf
	}
	c.dir, c.merges = dir, make(chan personMerge)
	c.process.version, c.process.account = o.Version, client
	store.Read(func(s *v3.State) {
		if !s.Native() && s.Imported != nil {
			err = errors.New("this journal still follows 2.x, run crq migrate first")
		}
		for _, r := range s.Repos() {
			opts.Repos = append(opts.Repos, r.Repo)
		}
	})
	if err != nil {
		return nil, err
	}
	opts.Secret = []byte(o.WebhookSecret)
	if err := c.startIntake(opts, client); err != nil {
		return nil, err
	}
	if err := c.activateNative(ctx, dir, o.takeOver, client); err != nil {
		return nil, err
	}
	local, err := listenLocal(dir)
	if err != nil {
		return nil, err
	}
	// Nobody is answered on it before the journal is ready.
	if err := c.prepare(); err != nil {
		local.Close()
		return nil, err
	}
	fmt.Fprintln(os.Stderr, "crq writer on", local.Addr())
	return &Writer{c, store, local}, nil
}

func listenLocal(dir string) (net.Listener, error) {
	path := filepath.Join(dir, "control.sock")
	// Only the journal lock owner may clean up its socket after a crash.
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("reserved socket path %q is occupied", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func (c *control) web(addr string) http.Handler {
	pages := c.pages()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr {
			http.Error(w, "unexpected host", http.StatusForbidden)
			return
		}
		pages.ServeHTTP(w, r)
	})
}

func (c *control) pages() http.Handler {
	mux := http.NewServeMux()
	c.reads(mux)
	if c.intake != nil {
		mux.Handle("POST /webhook", c.intake.Webhook())
	}
	mux.Handle("/api/dashboard/", c.browser())
	mux.Handle("/", dashboard.Handler())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w = &pageErrors{ResponseWriter: w}
		}
		mux.ServeHTTP(w, r)
	})
}

// pageErrors gives a page the refusals that a command line reads as text.
type pageErrors struct {
	http.ResponseWriter
	status int // of a refusal that still has to say why
}

func (w *pageErrors) WriteHeader(status int) {
	if status >= 400 && strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		w.status = status
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *pageErrors) Write(text []byte) (int, error) {
	if w.status == 0 {
		return w.ResponseWriter.Write(text)
	}
	code := w.Header().Get(codeHeader)
	w.Header().Del(codeHeader)
	w.Header().Set("Content-Type", "application/json")
	w.ResponseWriter.WriteHeader(w.status)
	w.status = 0
	return len(text), json.NewEncoder(w.ResponseWriter).Encode(struct {
		Error string `json:"error"`
		Code  string `json:"code,omitempty"`
	}{strings.TrimSpace(string(text)), code})
}

// Unwrap lets a stream flush through it.
func (w *pageErrors) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// prepare must finish before anyone can read the journal. Until then an old
// observation would still pass for a current one.
func (c *control) prepare() error {
	if err := c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
		if s.Seq > 0 {
			return v3.Event{}, errUnchanged
		}
		return v3.Event{Policy: &v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{}}}, nil
	}); err != nil && !errors.Is(err, errUnchanged) {
		return err
	}
	if err := c.learnReviewers(catalog.Reviewers()); err != nil {
		return err
	}
	// A missing watch flag after a restart must not convert an old GitHub
	// snapshot into authoritative manual input.
	return c.invalidate(func(j *v3.Job) bool {
		return j.HasSnapshot() || c.intake != nil && c.intake.Watches(j.Pull.Repo)
	})
}

func (c *control) run(parent context.Context, local, web net.Listener) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var group sync.WaitGroup
	errs := make(chan error, 2)
	start := func(l net.Listener, h http.Handler) *http.Server {
		server := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, IdleTimeout: time.Minute,
			BaseContext: func(net.Listener) context.Context { return ctx }}
		group.Go(func() { errs <- server.Serve(l) })
		return server
	}
	servers := []*http.Server{start(local, c.local())}
	if web != nil {
		servers = append(servers, start(web, c.web(web.Addr().String())))
	}
	if c.intake != nil {
		group.Go(func() { c.intake.Run(ctx) })
	}
	if c.active != nil {
		group.Go(func() { c.sendCommands(ctx) })
		group.Go(func() { c.runPRCommands(ctx) })
		group.Go(func() { c.keepReports(ctx) })
	}
	if c.owners != nil {
		group.Go(func() { c.followRepos(ctx) })
	}
	group.Go(func() { c.process.follow(ctx) })
	var err error
	select {
	case <-parent.Done():
	case err = <-errs:
	}
	cancel()
	close(c.stopping)
	shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	for _, server := range servers {
		if e := server.Shutdown(shutdown); e != nil {
			server.Close()
			if err == nil {
				err = e
			}
		}
	}
	group.Wait()
	return err
}
