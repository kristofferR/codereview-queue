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

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/dashboard"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

func serve(ctx context.Context, dir string, args []string, connect gatewayFunc) error {
	fs := flag.NewFlagSet("crq-v3 serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", "", "optional loopback dashboard address, e.g. 127.0.0.1:7788")
	repos := fs.String("watch", "", "comma-separated owner/repo list to observe through the GitHub gateway")
	allowed := fs.String("allow-autofix", "", "permit a worker for watched owner/repo@host[:t3|codex] pairs")
	propagate := fs.String("allow-propagation", "", "repositories allowed to propagate reviewed fixes up a native stack")
	active := fs.String("active", "", "enable dispatch on the exact imported ownership ID")
	own := fs.Bool("own", false, "act on the repositories and rules this journal itself holds")
	takeOver := fs.Bool("take-over", false, "act with a moved or restored journal, once its original is gone")
	allowReports := fs.String("allow-reports", "", "repositories allowed to publish summaries")
	allowCleanup := fs.String("allow-cleanup", "", "repositories allowed to remove archived bot comments")
	allowReruns := fs.String("allow-reruns", "", "repositories allowed to retry failed Actions jobs")
	var opts intake.Config
	fs.DurationVar(&opts.SweepInterval, "sweep", 15*time.Minute, "fallback discovery interval")
	fs.IntVar(&opts.WebhookPerHour, "webhook-budget", 240, "maximum webhook observations per hour")
	fs.IntVar(&opts.PollPerHour, "poll-budget", 120, "maximum fallback observations per hour")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || opts.SweepInterval <= 0 || opts.WebhookPerHour <= 0 || opts.PollPerHour <= 0 {
		return errors.New("serve requires a positive sweep interval and budgets, and no positional arguments")
	}
	if *listen != "" {
		host, _, err := net.SplitHostPort(*listen)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			return errors.New("--listen requires a numeric loopback IP and port")
		}
	}
	store, err := journal.Open(dir)
	if err != nil {
		return err
	}
	defer store.Close()
	c := newControl(store)
	store.Read(func(s *v3.State) {
		switch err = nil; {
		case s.Native() && !*own:
			err = errors.New("this journal holds its own repositories, start it with --own")
		case *own && !s.Native() && s.Imported != nil:
			// Its requests need v2's fence and its share of the allowance.
			err = errors.New("this journal was transferred from 2.x, run crq migrate first")
		}
		for _, r := range s.Repos() {
			if *own {
				opts.Repos = append(opts.Repos, r.Repo)
			}
		}
	})
	if err != nil {
		return err
	}
	if *takeOver && !*own {
		return errors.New("--take-over belongs to --own")
	}
	if *own && (*active != "" || *repos != "") {
		return errors.New("--own takes its repositories from the journal, without --active or --watch")
	}
	if *repos != "" || *own {
		if !*own {
			opts.Repos = strings.Split(*repos, ",")
		}
		opts.Secret = []byte(os.Getenv("CRQ_V3_WEBHOOK_SECRET"))
		if err := c.startIntake(opts, *active != "" || *own, connect); err != nil {
			return err
		}
	}
	if *allowed != "" {
		c.fixHosts = map[string]string{}
		c.fixRunners = map[string]string{}
		for _, pair := range strings.Split(*allowed, ",") {
			repo, host, ok := strings.Cut(strings.ToLower(pair), "@")
			host, runner, named := strings.Cut(host, ":")
			if !named {
				runner = "t3"
			}
			if *own && ok && c.intake != nil && !c.intake.Watches(repo) {
				fmt.Fprintf(os.Stderr, "crq-v3: --allow-autofix names %s, which this journal does not review\n", repo)
				continue
			}
			if !ok || host == "" || !v3.AutomatedRunner(runner) || c.intake == nil || !c.intake.Watches(repo) || c.fixHosts[repo] != "" {
				return errors.New("--allow-autofix needs one owner/repo@host[:t3|codex] per permitted watched repository")
			}
			c.fixHosts[repo], c.fixRunners[repo] = host, runner
		}
	}
	if *own {
		if err := c.activateNative(ctx, dir, *takeOver, connect); err != nil {
			return err
		}
	} else if err := c.activate(ctx, dir, *active, opts.Repos, func() (*fleet, error) { return openFleet(connect) }); err != nil {
		return err
	}
	if err := c.configureReports(ctx, *allowReports, *allowCleanup, *allowReruns); err != nil {
		return err
	}
	if err := c.configurePropagation(*propagate); err != nil {
		return err
	}
	local, err := listenLocal(dir)
	if err != nil {
		return err
	}
	defer local.Close()
	var web net.Listener
	if *listen != "" {
		web, err = net.Listen("tcp", *listen)
		if err != nil {
			return err
		}
		defer web.Close()
		fmt.Fprintln(os.Stderr, "crq-v3 dashboard at http://"+web.Addr().String())
	}
	fmt.Fprintln(os.Stderr, "crq-v3 writer on", local.Addr())
	return c.run(ctx, local, web)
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
	mux := http.NewServeMux()
	c.reads(mux)
	if c.intake != nil {
		mux.Handle("POST /webhook", c.intake.Webhook())
	}
	mux.Handle("/", dashboard.Handler())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr {
			http.Error(w, "unexpected host", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		mux.ServeHTTP(w, r)
	})
}

func (c *control) run(parent context.Context, local, web net.Listener) error {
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
	if err := c.invalidate(func(j *v3.Job) bool {
		return j.HasSnapshot() || c.intake != nil && c.intake.Watches(j.Pull.Repo)
	}); err != nil {
		return err
	}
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
