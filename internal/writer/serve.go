package writer

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/dashboard"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

// Options are what an operator allows beyond reviewing, and how often the
// writer looks at GitHub.
type Options struct {
	autofix, propagation, reports, cleanup, reruns string
	takeOver                                       bool
	intake                                         intake.Config
}

func (o *Options) Register(fs *flag.FlagSet) {
	fs.BoolVar(&o.takeOver, "take-over", false, "act with a moved or restored journal, once its original is gone")
	fs.StringVar(&o.autofix, "allow-autofix", "", "permit a worker for reviewed owner/repo@host[:t3|codex] pairs")
	fs.StringVar(&o.propagation, "allow-propagation", "", "repositories allowed to propagate reviewed fixes up a native stack")
	fs.StringVar(&o.reports, "allow-reports", "", "repositories allowed to publish summaries")
	fs.StringVar(&o.cleanup, "allow-cleanup", "", "repositories allowed to remove archived bot comments")
	fs.StringVar(&o.reruns, "allow-reruns", "", "repositories allowed to retry failed Actions jobs")
	fs.DurationVar(&o.intake.SweepInterval, "sweep", 15*time.Minute, "fallback discovery interval")
	fs.IntVar(&o.intake.WebhookPerHour, "webhook-budget", 240, "maximum webhook observations per hour")
	fs.IntVar(&o.intake.PollPerHour, "poll-budget", 120, "maximum fallback observations per hour")
}

func serve(ctx context.Context, dir string, args []string, connect gatewayFunc) error {
	fs := flag.NewFlagSet("crq-v3 serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", "", "optional loopback dashboard address, e.g. 127.0.0.1:7788")
	repos := fs.String("watch", "", "comma-separated owner/repo list to observe through the GitHub gateway")
	active := fs.String("active", "", "enable dispatch on the exact imported ownership ID")
	own := fs.Bool("own", false, "act on the repositories and rules this journal itself holds")
	var o Options
	o.Register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("serve takes no positional arguments")
	}
	if *listen != "" {
		host, _, err := net.SplitHostPort(*listen)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			return errors.New("--listen requires a numeric loopback IP and port")
		}
	}
	// Take the address first. A writer that cannot start leaves no trace in
	// its journal.
	var web net.Listener
	if *listen != "" {
		var err error
		web, err = net.Listen("tcp", *listen)
		if err != nil {
			return err
		}
		defer web.Close()
		fmt.Fprintln(os.Stderr, "crq-v3 dashboard at http://"+web.Addr().String())
	}
	w, err := open(ctx, dir, o, *own, *active, *repos, connect, intakeClient)
	if err != nil {
		return err
	}
	defer w.Close()
	return w.c.run(ctx, w.local, web)
}

// Writer is an open journal with its private control socket. Nothing else
// can write to either until it is closed.
type Writer struct {
	c     *control
	store *journal.Store
	local net.Listener
}

// Open starts a journal that owns its settings, inside a process that owns
// the GitHub client. connect is asked for that client by the name its
// requests are counted under.
func Open(ctx context.Context, dir string, o Options, connect func(caller string) (*gh.GitHub, crq.Config, error)) (*Writer, error) {
	return open(ctx, dir, o, true, "", "", connect, connect)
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

func open(ctx context.Context, dir string, o Options, own bool, active, watch string, connect, observe gatewayFunc) (_ *Writer, err error) {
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
	store.Read(func(s *v3.State) {
		switch err = nil; {
		case s.Native() && !own:
			err = errors.New("this journal holds its own repositories, start it with --own")
		case own && !s.Native() && s.Imported != nil:
			// Its requests need v2's fence and its share of the allowance.
			err = errors.New("this journal was transferred from 2.x, run crq migrate first")
		}
		for _, r := range s.Repos() {
			if own {
				opts.Repos = append(opts.Repos, r.Repo)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if o.takeOver && !own {
		return nil, errors.New("--take-over belongs to --own")
	}
	if own && (active != "" || watch != "") {
		return nil, errors.New("--own takes its repositories from the journal, without --active or --watch")
	}
	if watch != "" || own {
		if !own {
			opts.Repos = strings.Split(watch, ",")
		}
		opts.Secret = []byte(os.Getenv("CRQ_V3_WEBHOOK_SECRET"))
		if err := c.startIntake(opts, active != "" || own, observe); err != nil {
			return nil, err
		}
	}
	if o.autofix != "" {
		c.fixHosts = map[string]string{}
		c.fixRunners = map[string]string{}
		for _, pair := range strings.Split(o.autofix, ",") {
			repo, host, ok := strings.Cut(strings.ToLower(pair), "@")
			host, runner, named := strings.Cut(host, ":")
			if !named {
				runner = "t3"
			}
			if own && ok && c.intake != nil && !c.intake.Watches(repo) {
				fmt.Fprintf(os.Stderr, "crq-v3: --allow-autofix names %s, which this journal does not review\n", repo)
				continue
			}
			if !ok || host == "" || !v3.AutomatedRunner(runner) || c.intake == nil || !c.intake.Watches(repo) || c.fixHosts[repo] != "" {
				return nil, errors.New("--allow-autofix needs one owner/repo@host[:t3|codex] per permitted watched repository")
			}
			c.fixHosts[repo], c.fixRunners[repo] = host, runner
		}
	}
	if own {
		err = c.activateNative(ctx, dir, o.takeOver, connect)
	} else {
		err = c.activate(ctx, dir, active, opts.Repos, func() (*fleet, error) { return openFleet(connect) })
	}
	if err != nil {
		return nil, err
	}
	if err := c.configureReports(ctx, o.reports, o.cleanup, o.reruns); err != nil {
		return nil, err
	}
	if err := c.configurePropagation(o.propagation); err != nil {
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
	fmt.Fprintln(os.Stderr, "crq-v3 writer on", local.Addr())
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
	mux.Handle("/", dashboard.Handler())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		mux.ServeHTTP(w, r)
	})
}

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
	var err error
	select {
	case <-parent.Done():
	case err = <-errs:
	}
	cancel()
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
