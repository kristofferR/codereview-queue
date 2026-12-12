// crq-v3 is an independent, proposal-only control plane. An optional
// observer uses the installed crq gateway for read-only GitHub queries.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/migrate"
)

const usage = `crq-v3 [--dir PATH] COMMAND

  serve [--listen 127.0.0.1:7788] [--watch owner/repo,...]   Own the journal
  status                       Jobs, review budgets and intake health
  policy [FILE]                Read or replace the ordered policy
  rule set ID REPO [flags]     Upsert a rule (use * for fleet scope)
  rule remove ID               Remove one rule
  event FILE                   Submit one pull, review, resolution or priority
  why REPO PR                  Explain the decision for a job
  wait REPO PR                 Attach until the decision leaves wait
  next REVIEWER                Preview the next eligible handoff
  take REVIEWER                Record one handoff and return it to a worker
  summary REPO PR              Render the proposed living comment
  plan FILE                    Propose summary and cleanup against a live snapshot

Offline commands need no server or GitHub credentials.
  catalog                      Starter reviewer catalog, no active rules
  replay TRACE [POLICY]        Replay JSONL, optionally preview a policy at the end
  replay TRACE --why REPO PR   Stream that PR's decisions at each journal record
  migrate SNAPSHOT BASELINE    Preview a v2 export using an explicit host baseline

Use - for stdin. event and plan also accept inline JSON.
The writer never executes reviewer commands or posts to GitHub.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	input, closeInput := interruptibleInput(ctx, os.Stdin)
	defer closeInput()
	if err := run(ctx, os.Args[1:], input, os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "crq-v3:", err)
		os.Exit(1)
	}
}

type lazyInput struct {
	io.Reader
	start func()
}

func (in lazyInput) Read(p []byte) (int, error) {
	in.start()
	return in.Reader.Read(p)
}

// An inherited stdin descriptor may not support interrupting an OS read.
// Forward it only on first use, so background writers never read the terminal.
func interruptibleInput(ctx context.Context, source io.Reader) (io.Reader, func()) {
	r, w := io.Pipe()
	stop := context.AfterFunc(ctx, func() { w.CloseWithError(ctx.Err()) })
	start := sync.OnceFunc(func() {
		go func() {
			_, err := io.Copy(w, source)
			w.CloseWithError(err)
		}()
	})
	return lazyInput{r, start}, func() {
		stop()
		r.Close()
	}
}

func defaultDir() string {
	if dir := os.Getenv("CRQ_V3_DIR"); dir != "" {
		return dir
	}
	root := os.Getenv("XDG_STATE_HOME")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		root = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(root, "crq", "v3")
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("crq-v3", flag.ContinueOnError)
	dir := fs.String("dir", defaultDir(), "directory holding the local journal and control socket")
	fs.Usage = func() { fmt.Fprint(out, usage) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	args = fs.Args()
	if len(args) == 0 || args[0] == "help" {
		fmt.Fprint(out, usage)
		return nil
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "catalog":
		if len(args) != 0 {
			return errors.New("usage: crq-v3 catalog")
		}
		return printJSON(out, v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{}})
	case "replay":
		return replay(args, in, out)
	case "migrate":
		if len(args) != 2 || args[0] == "-" && args[1] == "-" {
			return errors.New("usage: crq-v3 migrate SNAPSHOT BASELINE")
		}
		baseline, err := readPolicy(args[1], in)
		if err != nil {
			return err
		}
		data, err := readInput(args[0], in)
		if err != nil {
			return err
		}
		if baseline.Reviewers == nil {
			baseline.Reviewers = catalog.Reviewers()
		}
		report, err := migrate.Preview(data, baseline, time.Now().UTC())
		if err != nil {
			return err
		}
		return printJSON(out, report)
	}
	if *dir == "" {
		return errors.New("set --dir or CRQ_V3_DIR")
	}
	if cmd == "serve" {
		return serve(ctx, *dir, args)
	}
	method, path, body, err := command(cmd, args, in)
	if err != nil {
		return err
	}
	return request(ctx, filepath.Join(*dir, "control.sock"), method, path, body, out)
}

func printJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func readInput(arg string, in io.Reader) ([]byte, error) {
	switch {
	case arg == "-":
	case strings.HasPrefix(strings.TrimSpace(arg), "{"):
		in = strings.NewReader(arg)
	default:
		file, err := os.Open(arg)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		in = file
	}
	data, err := io.ReadAll(io.LimitReader(in, v3.MaxRecordSize+1))
	if len(data) > v3.MaxRecordSize {
		return nil, errors.New("input exceeds 16 MiB")
	}
	return data, err
}

func readPolicy(arg string, in io.Reader) (v3.Policy, error) {
	var p v3.Policy
	data, err := readInput(arg, in)
	if err != nil {
		return p, err
	}
	if err := v3.Decode(data, &p); err != nil {
		return p, err
	}
	if p.Rules == nil {
		return p, errors.New("policy needs rules, use an explicit [] to remove them")
	}
	return p, nil
}

func replay(args []string, in io.Reader, out io.Writer) error {
	timeline := len(args) == 4 && args[1] == "--why"
	if !timeline && (len(args) < 1 || len(args) > 2 || len(args) == 2 && args[0] == "-" && args[1] == "-") {
		return errors.New("usage: crq-v3 replay TRACE [POLICY | --why REPO PR]")
	}
	trace := in
	if args[0] != "-" {
		f, err := os.Open(args[0])
		if err != nil {
			return err
		}
		defer f.Close()
		trace = f
	}
	if timeline {
		repo, pr, err := parseTarget(args[2], args[3])
		if err != nil {
			return err
		}
		enc := json.NewEncoder(out)
		key := v3.Key(repo, pr)
		s, err := v3.ReplayEach(trace, func(s *v3.State) error {
			if s.Jobs[key] == nil {
				return nil
			}
			d, err := s.Why(repo, pr, s.Now)
			if err != nil {
				return err
			}
			return enc.Encode(struct {
				Sequence uint64    `json:"sequence"`
				At       time.Time `json:"at"`
				v3.Decision
			}{s.Seq, s.Now, d})
		})
		if err == nil && s.Jobs[key] == nil {
			return fmt.Errorf("unknown job %s", key)
		}
		return err
	}
	s, err := v3.Replay(trace)
	if err != nil {
		return err
	}
	if len(args) == 2 {
		p, err := readPolicy(args[1], in)
		if err != nil {
			return err
		}
		p = p.WithCatalog(s.Policy.Reviewers)
		if err := s.Apply(v3.Event{At: s.Now, Policy: &p}); err != nil {
			return err
		}
	}
	return printJSON(out, overview(s, s.Now))
}

func parseTarget(repo, number string) (string, int, error) {
	repo = strings.ToLower(repo)
	pr, err := strconv.Atoi(number)
	if !v3.ValidRepo(repo) || err != nil || pr <= 0 {
		return "", 0, errors.New("expected owner/repo and a positive PR number")
	}
	return repo, pr, nil
}

func command(cmd string, args []string, in io.Reader) (string, string, []byte, error) {
	switch cmd {
	case "status", "policy":
		if len(args) == 0 {
			if cmd == "status" {
				cmd = "overview"
			}
			return "GET", "/api/" + cmd, nil, nil
		}
		if cmd == "policy" && len(args) == 1 {
			p, err := readPolicy(args[0], in)
			if err != nil {
				return "", "", nil, err
			}
			data, err := json.Marshal(p)
			return "PUT", "/api/policy", data, err
		}
	case "event", "plan":
		if len(args) == 1 {
			data, err := readInput(args[0], in)
			return "POST", "/api/" + cmd, data, err
		}
	case "rule":
		if len(args) == 2 && args[0] == "remove" && args[1] != "" {
			return "DELETE", "/api/rule?id=" + url.QueryEscape(args[1]), nil, nil
		}
		if len(args) > 0 && args[0] == "set" {
			rule, err := parseRule(args[1:])
			if err != nil {
				return "", "", nil, err
			}
			data, err := json.Marshal(rule)
			return "PUT", "/api/rule", data, err
		}
	case "why", "wait", "summary":
		if len(args) == 2 {
			repo, pr, err := parseTarget(args[0], args[1])
			if err != nil {
				return "", "", nil, err
			}
			return "GET", fmt.Sprintf("/api/%s?repo=%s&pr=%d", cmd, url.QueryEscape(repo), pr), nil, nil
		}
	case "next", "take":
		if len(args) == 1 && args[0] != "" {
			method := "GET"
			if cmd == "take" {
				method = "POST"
			}
			return method, "/api/" + cmd + "?reviewer=" + url.QueryEscape(args[0]), nil, nil
		}
	}
	return "", "", nil, fmt.Errorf("invalid %q command or arguments, see crq-v3 help", cmd)
}

// Only the writer opens the journal. SSH can forward this Unix socket to a
// second machine without exposing a privileged TCP endpoint.
func request(ctx context.Context, socket, method, path string, body []byte, out io.Writer) error {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socket)
	}}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, method, "http://crq"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return fmt.Errorf("contact v3 writer: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	_, err = io.Copy(out, resp.Body)
	return err
}
