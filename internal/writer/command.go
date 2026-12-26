// Package writer runs the journal: it asks for reviews, answers agents and
// serves the dashboard. Its commands talk to a running one.
// Live effects require explicit activation, and publication additionally
// requires a trusted validator.
package writer

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

//go:embed agent_contract.json
var checkoutContract []byte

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
func Input(ctx context.Context, source io.Reader) (io.Reader, func()) {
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

// Command runs one command. link reaches the writer. dir is its directory when
// it runs on this machine, and empty when it runs on another one.
func Command(ctx context.Context, link http.RoundTripper, dir, cmd string, args []string, in io.Reader, out io.Writer) error {
	switch cmd {
	case "resolve", "decline":
		return threadCommand(ctx, cmd, args, out, gatewayClient)
	case "contract":
		_, err := out.Write(checkoutContract)
		return errors.Join(err, noArguments(cmd, args))
	case "catalog":
		if err := noArguments(cmd, args); err != nil {
			return err
		}
		return printJSON(out, v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{}})
	case "replay":
		return replay(args, in, out)
	case "validate":
		if len(args) != 4 {
			return errors.New("usage: crq validate OWNER/REPO LOCAL_SOURCE COMMIT ABSOLUTE_PROFILE.json")
		}
		id, err := autofix.ValidateCommit(ctx, args[0], args[1], args[2], args[3])
		if err != nil {
			return err
		}
		return printJSON(out, map[string]string{"repo": args[0], "commit": args[2], "validator": id, "status": "passed"})
	case "review":
		if len(args) == 0 || strings.HasPrefix(args[0], "-") {
			return localReview(ctx, args, out)
		}
	}
	if cmd == "fixer" { // its host check needs no journal yet
		return fixerCommand(ctx, dir, args, out)
	}
	local := map[string]func() error{
		"review": func() error {
			return queuedReview(ctx, dir, args, out, subscriptionReview{autofix.CheckCodexReview, autofix.ReviewInput.Review})
		},
		"autofix": func() error { return fixCommand(ctx, dir, args, in, out) },
		"report":  func() error { return reportCommand(ctx, dir, args, out) },
		"describe": func() error {
			return describeCommand(ctx, dir, args, out, describer{autofix.CheckCodexReview, autofix.DescribeInput.Describe})
		},
		"propagate": func() error { return propagateCommand(ctx, dir, args, out) },
	}[cmd]
	if local == nil {
		return queueCommand(ctx, link, cmd, args, in, out)
	}
	if dir == "" {
		return errElsewhere
	}
	return local()
}

var errWriterDir = errors.New("no directory for the journal, set CRQ_DIR")

var errElsewhere = errors.New("run this command on the machine crq serve runs on")

func noArguments(cmd string, args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("%s takes no arguments", cmd)
	}
	return nil
}

// queueCommand asks a running writer, here or behind another machine's
// gateway. The writer decides what it does for which of them.
func queueCommand(ctx context.Context, link http.RoundTripper, cmd string, args []string, in io.Reader, out io.Writer) error {
	if agentInvocation(cmd, args) {
		return agentCommand(ctx, link, cmd, args, out)
	}
	if cmd == "status" && len(args) > 0 && args[0] == "--suggestions" {
		path := "/api/suggestions"
		if len(args) == 2 && v3.ValidRepo(strings.ToLower(args[1])) {
			path += "?repo=" + url.QueryEscape(strings.ToLower(args[1]))
		} else if len(args) != 1 {
			return errors.New("usage: crq status --suggestions [REPO]")
		}
		return send(ctx, link, "GET", path, nil, out)
	}
	if cmd == "status" && (len(args) == 0 || len(args) == 1 && args[0] != "--line") {
		var b bytes.Buffer
		if err := send(ctx, link, "GET", "/api/overview", nil, &b); err != nil {
			return err
		}
		if len(args) == 1 && args[0] != "--json" {
			return errors.New("usage: crq status [REPO PR] [--line | --json]")
		} else if len(args) == 1 {
			_, err := b.WriteTo(out)
			return err
		}
		return statusTable(b.Bytes(), out)
	}
	if cmd == "status" && len(args) > 0 && args[len(args)-1] == "--line" {
		args = args[:len(args)-1]
		method, path, _, err := command(cmd, args, nil)
		if err != nil {
			return err
		}
		var b bytes.Buffer
		if err := send(ctx, link, method, path, nil, &b); err != nil {
			return err
		}
		return statusLine(b.Bytes(), len(args) == 2, out)
	}
	method, path, body, err := command(cmd, args, in)
	if err != nil {
		return err
	}
	return send(ctx, link, method, path, body, out)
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
	const usage = "usage: crq replay TRACE [--at TIME] [POLICY | --rule ID REPO ... | --remove ID] or replay TRACE --why REPO PR"
	if len(args) == 0 {
		return errors.New(usage)
	}
	opts := args[1:]
	var at time.Time
	if len(opts) >= 2 && opts[0] == "--at" {
		t, err := time.Parse(time.RFC3339, opts[1])
		if err != nil || t.IsZero() {
			return errors.New("expected --at with an RFC3339 timestamp")
		}
		at, opts = t.UTC(), opts[2:]
	}
	var edit *v3.RuleEdit
	timeline := len(opts) == 3 && opts[0] == "--why" && at.IsZero()
	switch {
	case timeline, len(opts) == 0:
	case opts[0] == "--rule":
		r, err := parseRule(opts[1:])
		if err != nil {
			return err
		}
		edit = &v3.RuleEdit{ID: r.ID, Set: &r}
	case opts[0] == "--remove" && len(opts) == 2:
		edit = &v3.RuleEdit{ID: opts[1]}
	case len(opts) != 1 || strings.HasPrefix(opts[0], "--") || args[0] == "-" && opts[0] == "-":
		return errors.New(usage)
	}
	trace := in
	if args[0] != "-" {
		f, err := journal.Trace(args[0]) // also a segment, or a writer's whole directory
		if err != nil {
			return err
		}
		defer f.Close()
		trace = f
	}
	if timeline {
		repo, pr, err := parseTarget(opts[1], opts[2])
		if err != nil {
			return err
		}
		enc := json.NewEncoder(out)
		key, seen := v3.Key(repo, pr), false
		_, err = v3.ReplayEach(trace, func(s *v3.State) error {
			if s.Jobs[key] == nil {
				return nil // not yet, or trimmed long after it merged
			}
			seen = true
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
		if err == nil && !seen {
			return fmt.Errorf("unknown job %s", key)
		}
		return err
	}
	s, err := v3.Replay(trace)
	if err != nil {
		return err
	}
	if at.IsZero() {
		at = s.Now
	} else if at.Before(s.Now) {
		return errors.New("--at precedes the last journal record")
	}
	// Apply one hypothetical edit at the last recorded instant. A later
	// evaluation can then show a deadline or expiry without inventing work.
	if len(opts) > 0 {
		e := v3.Event{At: s.Now, Version: v3.JournalVersion, RuleEdit: edit}
		if edit == nil {
			p, err := readPolicy(opts[0], in)
			if err != nil {
				return err
			}
			p = p.WithCatalog(s.Policy.Reviewers)
			e.Policy = &p
		}
		if _, err := s.Apply(e); err != nil {
			return err
		}
	}
	return printJSON(out, overview(s, at))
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
	if cmd == "status" && len(args) == 2 {
		cmd = "why"
	}
	switch cmd {
	case "reconcile-v2":
		return reconcileV2Command(args)
	case "repos", "reviewers", "filters":
		return settingsCommand(cmd, args)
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
	case "hold", "unhold", "prioritize", "cancel":
		return steeringCommand(cmd, args)
	case "event", "plan", "work":
		if len(args) == 1 {
			data, err := readInput(args[0], in)
			return "POST", "/api/" + cmd, data, err
		}
	case "rule":
		if len(args) == 2 && args[0] == "remove" && args[1] != "" {
			return "DELETE", "/api/rule?id=" + url.QueryEscape(args[1]), nil, nil
		}
		if len(args) > 0 && (args[0] == "set" || args[0] == "preview") {
			rule, err := parseRule(args[1:])
			if err != nil {
				return "", "", nil, err
			}
			data, err := json.Marshal(rule)
			if args[0] == "preview" {
				return "POST", "/api/rule/preview", data, err
			}
			return "PUT", "/api/rule", data, err
		}
	case "why", "wait", "summary", "refresh":
		if len(args) == 2 {
			repo, pr, err := parseTarget(args[0], args[1])
			if err != nil {
				return "", "", nil, err
			}
			method := "GET"
			if cmd == "refresh" {
				method = "POST"
			}
			return method, fmt.Sprintf("/api/%s?repo=%s&pr=%d", cmd, url.QueryEscape(repo), pr), nil, nil
		}
	case "next", "take":
		if cmd == "take" && len(args) == 3 && args[0] != "" && args[1] == "--id" && args[2] != "" {
			return "POST", "/api/take?reviewer=" + url.QueryEscape(args[0]) + "&id=" + url.QueryEscape(args[2]), nil, nil
		}
		if len(args) == 1 && args[0] != "" {
			method := "GET"
			if cmd == "take" {
				method = "POST"
			}
			return method, "/api/" + cmd + "?reviewer=" + url.QueryEscape(args[0]), nil, nil
		}
	}
	return "", "", nil, fmt.Errorf("invalid %q command or arguments, see crq help", cmd)
}

// Socket reaches the writer whose directory is on this machine.
func Socket(dir string) *http.Transport {
	return socketTransport(filepath.Join(dir, "control.sock"))
}

func socketTransport(socket string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socket)
	}}
}

// Only the writer opens the journal. Administrative and worker commands
// remain on its private Unix socket.
func request(ctx context.Context, socket, method, path string, body []byte, out io.Writer) error {
	tr := socketTransport(socket)
	defer tr.CloseIdleConnections()
	return send(ctx, tr, method, path, body, out)
}

func send(ctx context.Context, link http.RoundTripper, method, path string, body []byte, out io.Writer) error {
	if method == http.MethodGet && strings.HasPrefix(path, "/api/wait?") {
		return waitResponse(ctx, link, path, out)
	}
	return exchange(ctx, link, method, path, body, out)
}

var errRestart = errors.New("crq serve is restarting")

// A wait observes durable state. Reattach after a dropped connection, but
// never retry writes or concatenate a partial response with the new one.
func waitResponse(ctx context.Context, tr http.RoundTripper, path string, out io.Writer) error {
	again := false
	for delay := 100 * time.Millisecond; ; delay = min(2*delay, 5*time.Second) {
		var b bytes.Buffer
		err := exchange(ctx, tr, http.MethodGet, path, nil, &b)
		if err == nil {
			if !json.Valid(b.Bytes()) {
				return errors.New("unreadable answer from crq serve")
			}
			_, err = b.WriteTo(out)
			return err
		}
		var netErr net.Error
		if !again && errors.Is(err, os.ErrNotExist) {
			return err // no writer has ever listened there
		}
		again = true
		if !errors.As(err, &netErr) && !errors.Is(err, errRestart) &&
			!errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func exchange(ctx context.Context, tr http.RoundTripper, method, path string, body []byte, out io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, method, "http://crq"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	write := method != http.MethodGet && path != "/api/rule/preview" && path != "/api/plan"
	uncertain := func(err error) error {
		if path == "/api/report" {
			return fmt.Errorf("report response lost, inspect the pending receipt and use --confirm before any further action: %w", err)
		}
		return fmt.Errorf("writer may have recorded the operation, check status or reuse the same take ID before retrying: %w", err)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		var op *net.OpError
		if write && !(errors.As(err, &op) && op.Op == "dial") {
			return uncertain(err)
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusServiceUnavailable && (path == "/api/work" || method == http.MethodGet &&
		(req.URL.Path == "/api/wait" || req.URL.Path == "/api/agent/wait")) {
		return errRestart
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if code := resp.Header.Get(codeHeader); resp.StatusCode == http.StatusBadRequest || code != "" {
			return &refusedAction{resp.StatusCode, code, errors.New(strings.TrimSpace(string(b)))} // the writer's own words
		}
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	if write {
		reply, err := io.ReadAll(resp.Body)
		if err != nil {
			return uncertain(err)
		}
		if !json.Valid(reply) {
			return uncertain(errors.New("invalid acknowledgement"))
		}
		_, err = out.Write(reply)
		return err
	}
	_, err = io.Copy(out, resp.Body)
	return err
}
