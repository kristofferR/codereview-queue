package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/config"
	"github.com/kristofferR/codereview-queue/internal/gateway"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/service"
	"github.com/kristofferR/codereview-queue/internal/writer"
)

func serveCommand(ctx context.Context, args []string, out io.Writer) error {
	install := len(args) > 0 && args[0] == "install"
	if install {
		args = args[1:]
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	addr := fs.String("addr", "127.0.0.1:7777", "address to listen on")
	allow := fs.String("allow-host", "", "other names this server is reached by, comma-separated")
	dir := fs.String("journal", journalDir(), "directory of the journal")
	var opts writer.Options
	opts.Register(fs)
	o := service.Options{Name: "serve"}
	if install {
		fs.BoolVar(&o.DryRun, "dry-run", false, "only show what it would do")
		fs.BoolVar(&o.SkipAuthCheck, "skip-auth-check", false, "the service will find a GitHub credential that this shell cannot read")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *dir == "" {
		return errors.New("usage: crq serve [install] [--addr HOST:PORT] [--allow-host NAMES] [--journal DIR], see crq help serve")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if started, err := os.Stat(filepath.Join(*dir, "events.jsonl")); cfg.Env()["CRQ_REPO"] != "" && (err != nil || started.Size() == 0) {
		return errors.New("this machine has a 2.x installation. Move it with crq migrate first, or remove CRQ_REPO from " + config.Path() + " to start over")
	}
	if install {
		if opts.TakesOver() {
			return errors.New("--take-over is for one start by hand, crq serve --take-over. The service would do it again wherever its files are copied")
		}
		o.DryRun = o.DryRun || cfg.DryRun
		// What the service runs is what was asked for here, without the
		// options of the installation itself. It starts in another directory
		// and does not see this shell's CRQ_DIR.
		fs.Visit(func(f *flag.Flag) {
			if !slices.Contains([]string{"dry-run", "skip-auth-check", "take-over", "journal"}, f.Name) {
				o.Args = append(o.Args, "--"+f.Name+"="+f.Value.String())
			}
		})
		abs, err := filepath.Abs(*dir)
		if err != nil {
			return err
		}
		o.Args = append(o.Args, "--journal", abs)
		plan, err := service.Install(ctx, o)
		return errors.Join(err, printJSON(out, plan))
	}
	if cfg.DryRun {
		return errors.New("crq serve acts on GitHub, so it does not run with CRQ_DRY_RUN")
	}
	cfg.ExportToken()
	client, err := gh.NewGitHub(ctx)
	if err != nil {
		return err
	}
	client.EnableGETCoalescing()
	client.EnableRequestLog("serve")
	// Clients wait out an exhausted quota themselves. This only absorbs the
	// short pauses GitHub asks for between bursts.
	client.LimitThrottleWait(10 * time.Second)
	client.SetLogger(stderrLogger{})
	listen, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	// The listener only knows the IP that a name in --addr stood for.
	return serve(ctx, cfg, client, listen, append(strings.Split(*allow, ","), *addr), *dir, opts)
}

// serve runs the GitHub gateway, the review writer and its dashboard
// in one process. They share one GitHub client, so one cache and one backoff.
func serve(ctx context.Context, cfg config.Config, client *gh.GitHub, listen net.Listener, allowHosts []string, dir string, opts writer.Options) error {
	defer listen.Close()
	opts.WebhookSecret, opts.Version = cfg.Env()["CRQ_V3_WEBHOOK_SECRET"], version
	opts.OnBehalfOf = strings.TrimSpace(cfg.Env()["CRQ_ON_BEHALF_OF"])
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(gh.WithCaller(ctx, "crq@"+cfg.Host))
	defer cancel()
	review, err := writer.Open(ctx, dir, opts, client)
	if err != nil {
		return err
	}
	defer review.Close()

	host, _ := os.Hostname()
	gate := gateway.New(gateway.Options{
		Addr: listen.Addr().String(), Host: host, AllowedHosts: allowHosts, Token: cfg.ServerToken,
		GitHub:   githubGateway{client: client},
		Requests: func(window time.Duration) any { return client.Requests(window) },
		Writer:   review.Remote(ctx),
	})
	mux := http.NewServeMux()
	gate.Register(mux)
	pages := review.Dashboard()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if err := gate.AddressedHere(r); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		pages.ServeHTTP(w, r)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second}
	stopped := make(chan error, 2)
	go func() { stopped <- server.Serve(listen) }()
	go func() { stopped <- review.Run(ctx) }()
	stderrLogger{}.Printf("serving on http://%s", listen.Addr())

	// Neither half is useful alone. Whichever ends first ends the other, and
	// the service manager restarts both. Nothing new is let in while the
	// writer finishes what it has started.
	var first error
	running := 2
	select {
	case <-ctx.Done():
	case first = <-stopped:
		running--
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	if server.Shutdown(shutdown) != nil {
		server.Close()
	}
	first = ended(first)
	for range running {
		first = errors.Join(first, ended(<-stopped))
	}
	return first
}

func ended(err error) error {
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
