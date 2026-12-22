package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/gateway"
	ghapi "github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/writer"
)

// serveJournal runs the GitHub gateway, the review writer and its dashboard
// in one process. They share one GitHub client, so one cache and one backoff.
func serveJournal(ctx context.Context, cfg crq.Config, client *ghapi.GitHub, listen net.Listener, allowHosts []string, dir string, opts writer.Options) error {
	defer listen.Close()
	dir, err := filepath.Abs(dir) // agents reach the writer through its directory
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ghapi.WithCaller(ctx, "crq-v3@"+cfg.Host))
	defer cancel()
	review, err := writer.Open(ctx, dir, opts, func(string) (*ghapi.GitHub, crq.Config, error) { return client, cfg, nil })
	if err != nil {
		return err
	}
	defer review.Close()

	host, _ := os.Hostname()
	gate := gateway.New(gateway.Options{
		Addr: listen.Addr().String(), Host: host, AllowedHosts: allowHosts, Token: cfg.ServerToken,
		GitHub:   githubGateway{client: client},
		Requests: func(window time.Duration) any { return client.Requests(window) },
		GateRepo: cfg.GateRepo,
		// The writer decides which repositories it answers for.
		AgentDir: func(string) (string, error) { return dir, nil },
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
