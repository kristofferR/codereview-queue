// Package writer owns an independent journal and the crq-v3 command line.
// Live effects require explicit activation, and publication additionally
// requires a trusted validator.
package writer

import (
	"bytes"
	"context"
	_ "embed"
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
	"github.com/kristofferR/codereview-queue/internal/v3/migrate"
)

//go:embed agent_contract.json
var checkoutContract []byte

const usage = `crq-v3 [--dir PATH | --agent-gateway] [--json] COMMAND

  serve [--listen 127.0.0.1:7788] [--watch owner/repo,...] [--active ID] [--allow-autofix owner/repo@host[:t3|codex]]
  serve --own [--take-over]    Act on what this journal holds. --take-over accepts a journal that was moved here
                               Own the journal and optionally permit local fixes
  status [REPO PR] [--line]    Fleet health or one PR's current decision
  status --suggestions [REPO]  Show reviewer matches from the latest repository scans
  contract                     Print the checkout agent's JSON contract offline
  refresh REPO PR              Read a watched PR through the writer's intake budget
  policy [FILE]                Read policy or replace it outside an active transfer
  rule set ID REPO [flags]     Upsert a rule (active transfers require one repo)
  rule preview ID REPO [flags] List affected jobs without applying the rule
      --deadline none | DURATION [--on-timeout skip|halt] [--deadline-for REVIEWER]
    --suggest-check APP:NAME --paths file,dir/  Recommend checks by changed path
  rule remove ID               Remove one rule
  repos                        List the repositories this journal reviews
  repos add REPO|OWNER/* [--autofix] [--merge squash|merge|rebase|off] [--keep-requests] [--commands] [--auto-report] [--auto-cleanup]
                               Review a repository, or everything an owner has. Again to change a setting
  repos remove REPO --reason TEXT
  reviewers [REPO]             Who reviews, which rules say so, and whose account is out
  reviewers set REPO|* --require NAMES [--optional NAMES] [--once NAMES] [--stage N]
                               List a repository's reviewers, or everyone's default
  reviewers clear REPO|*       Go back to the wider rules
  reviewers edit NAME [--cents N] [--slots N] [--interval D] [--lease D] [--self-start D] [--cleanup keep|minimize|delete]
                      [--command TEXT] [--login BOT | --model NAME --effort LEVEL]
                               Change or add a reviewer
  reviewers lift|restore NAME [--account OWNER] [--reason TEXT]
                               Mark a reviewer's account out, or back
  filters [set --skip-authors NAMES --skip-labels NAMES --skip-marker TEXT]
  event FILE                   Submit one pull, review, resolution or priority
  hold REPO PR --reason TEXT   Suspend a PR across pushes
  unhold REPO PR               Lift that hold
  prioritize REPO PR           Review this PR before the others
  resolve THREAD-ID...         Close review threads on GitHub
  decline THREAD-ID... --reason TEXT [--keep-open]
                               Answer review threads with why, and close them
  reconcile-v2 REPO PR [HEAD [--ids ID,...] --reason TEXT [--cancel-prior DIGEST]]
                               Inspect or verify ambiguous imported commands
  work FILE                    Claim, reconcile or acknowledge a local fix
  propagate REPO PR [--confirm DIGEST | --dispose DIGEST --reason TEXT]
                               Inspect or settle a stack update from the local fixer
  report REPO PR [--apply DIGEST | --confirm DIGEST]
                               Preview, authorize or reconcile one report action
  describe REPO PR --source PATH --head SHA (--check | --model NAME [--effort LEVEL])
                               Have a tool-free Codex model describe the change for the PR report
  autofix REPO PR --head SHA --source PATH [--runner t3|codex] --provider NAME --model NAME
                               Start a local fix with an optional --effort or --prompt FILE
  autofix REPO PR --resume N   Reattach to receipt N, including pending questions
  autofix REPO PR --cancel N   Request cancellation, keep ownership until confirmed
  autofix REPO PR --ack N      Acknowledge the result (use --reason for local work)
  autofix REPO PR --cleanup N  Remove a clean, reconciled checkout
  autofix REPO PR --abandon N --reason TEXT   Record verified recovery of an expired receipt
  why REPO PR                  Explain the decision for a job
  wait REPO PR                 Attach until the decision leaves wait
  next [REPO PR] [--wait]      Verify the current checkout and return one agent action
  next [REPO PR] --receipt N --renew
                               Recheck an expired manual claim in its original checkout
  wait --agent [REPO PR]       Wait for an agent action on the checked out branch
  feedback [REPO PR]           Inspect findings without claiming a job
  review --source PATH --base SHA --head SHA [--check | --model NAME [--effort LEVEL]]
                               Inspect a committed diff or send it to a tool-free Codex reviewer
  review NAME REPO PR --source PATH --head SHA --id KEY [--check | --digest SHA256]
                               Take one specific model review and record the result
  dismiss REPO PR ID... --reason TEXT   Record a ruling on assigned threadless findings
  unclaim [REPO PR]            Release the current checkout's manual claim
  fixer REPO [--runner t3|codex] --provider ID --model NAME [--publish --validate ABSOLUTE_PATH]
                               Run the bounded fixer for an enabled repository
  fixer --fleet ABSOLUTE_PATH [--once | --check | --check-host]
                               Share a concurrency limit or inspect readiness without claiming
  cutover check|take --repos owner/repo,... [--metered | --shared-primary]
                               [--carry-queue] [--new-repos owner/repo,...] BASELINE
                               Check or transfer idle v2 repositories into a fresh journal
                               Add --observe to check to compare open PRs without taking ownership
                               With --observe, use --fixer-report FILE to compare proposed file scopes
  cutover rollback-check|rollback  Rehearse or restore v2 with the writer stopped
  next REVIEWER                Preview the next eligible handoff
  take REVIEWER [--id ID]      Record a handoff or recover its original receipt
  summary REPO PR              Render the proposed living comment
  plan FILE                    Propose summary and cleanup against a live snapshot

Offline commands need no server or GitHub credentials.
  catalog                      Starter reviewer catalog, no active rules
  validate REPO SOURCE SHA PROFILE  Run isolated checks on a local commit
  shadow SNAPSHOT STATUS [--repo REPO]   Compare v2 and v3 observations
  shadow --summary REPORTS     Aggregate a JSONL comparison log
  replay TRACE [--at TIME] [POLICY | --rule ID REPO ... | --remove ID]
                               Preview policy at the end and inspect at TIME (RFC3339)
  replay TRACE --why REPO PR   Stream that PR's decisions at each journal record
                               TRACE is a journal, a segment or a writer's directory
  migrate SNAPSHOT BASELINE [--primary LOGIN] Preview a v2 export using an explicit host baseline
  rehearse SNAPSHOT BASELINE TRACE [--primary LOGIN] Check rollback against a v3 journal

Use - for stdin. event and plan also accept inline JSON.
JSON is the default. --json also formats failures on stderr.
Watching alone never enables review posts or fixes.
`

// Main runs the crq-v3 command line and exits the process on failure.
func Main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	input, closeInput := interruptibleInput(ctx, os.Stdin)
	defer closeInput()
	if err := run(ctx, os.Args[1:], input, os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		if slices.Contains(os.Args[1:], "--json") {
			json.NewEncoder(os.Stderr).Encode(map[string]string{"error": err.Error()})
		} else {
			fmt.Fprintln(os.Stderr, "crq-v3:", err)
		}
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

var errWriterDir = errors.New("set --dir or CRQ_V3_DIR")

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
	fs.SetOutput(io.Discard)
	fs.Bool("json", false, "format errors as JSON")
	dir := fs.String("dir", defaultDir(), "directory holding the local journal and control socket")
	agentGateway := fs.Bool("agent-gateway", false, "route interactive agent commands over the configured HTTPS gateway")
	server := fs.Bool("server", false, "use the crq serve --journal at CRQ_SERVER_URL")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(out, usage)
		}
		return err
	}
	args = fs.Args()
	if len(args) == 0 || args[0] == "help" {
		fmt.Fprint(out, usage)
		return nil
	}
	cmd, args := args[0], args[1:]
	if len(args) > 0 && args[len(args)-1] == "--json" && cmd != "summary" && cmd != "serve" {
		args = args[:len(args)-1]
	}
	if *agentGateway || *server {
		var hasDir bool
		fs.Visit(func(f *flag.Flag) { hasDir = hasDir || f.Name == "dir" })
		if hasDir || *agentGateway && (*server || !agentInvocation(cmd, args)) {
			return errors.New("--agent-gateway requires an interactive agent command, and neither it nor --server takes --dir")
		}
	}
	if *agentGateway {
		gateway, err := crq.NewWriterClient(true)
		if err != nil {
			return err
		}
		defer gateway.CloseIdleConnections()
		return agentCommand(ctx, gateway, cmd, args, out)
	}
	switch cmd {
	case "resolve", "decline":
		return threadCommand(ctx, cmd, args, out, gatewayClient)
	case "contract":
		if len(args) != 0 {
			return errors.New("usage: crq-v3 contract")
		}
		_, err := out.Write(checkoutContract)
		return err
	case "fixer":
		// Fleet host checks can run before there is a writer or state directory.
		return fixerCommand(ctx, *dir, args, out)
	case "review":
		if len(args) == 0 || strings.HasPrefix(args[0], "-") {
			return localReview(ctx, args, out)
		}
	case "validate":
		if len(args) != 4 {
			return errors.New("usage: crq-v3 validate OWNER/REPO LOCAL_SOURCE COMMIT ABSOLUTE_PROFILE.json")
		}
		id, err := autofix.ValidateCommit(ctx, args[0], args[1], args[2], args[3])
		if err != nil {
			return err
		}
		return printJSON(out, map[string]string{"repo": args[0], "commit": args[2], "validator": id, "status": "passed"})
	case "shadow":
		return shadowCommand(args, in, out)
	case "catalog":
		if len(args) != 0 {
			return errors.New("usage: crq-v3 catalog")
		}
		return printJSON(out, v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{}})
	case "replay":
		return replay(args, in, out)
	case "migrate", "rehearse":
		var primary string
		count := 2
		if cmd == "rehearse" {
			count++
		}
		if len(args) == count+2 && args[count] == "--primary" && strings.TrimSpace(args[count+1]) != "" {
			primary, args = args[count+1], args[:count]
		}
		if len(args) != count || args[0] == "-" && args[1] == "-" || count == 3 && args[2] == "-" && (args[0] == "-" || args[1] == "-") {
			return errors.New("expected SNAPSHOT BASELINE and a TRACE for rehearse, using stdin only once")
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
		if cmd == "rehearse" {
			trace := in
			if args[2] != "-" {
				f, err := os.Open(args[2])
				if err != nil {
					return err
				}
				defer f.Close()
				trace = f
			}
			report, err := migrate.Rehearse(data, baseline, primary, trace)
			if err != nil {
				return err
			}
			return printJSON(out, report)
		}
		report, err := migrate.Preview(data, baseline, primary, time.Now().UTC())
		if err != nil {
			return err
		}
		return printJSON(out, report)
	}
	if *server {
		link, err := crq.NewWriterClient(false)
		if err != nil {
			return err
		}
		defer link.CloseIdleConnections()
		return queueCommand(ctx, link, cmd, args, in, out)
	}
	if *dir == "" {
		return errWriterDir
	}
	if cmd == "serve" {
		return serve(ctx, *dir, args, gatewayClient)
	}
	if cmd == "cutover" {
		return cutoverCommand(ctx, *dir, args, in, out)
	}
	if cmd == "review" {
		return queuedReview(ctx, *dir, args, out, subscriptionReview{autofix.CheckCodexReview, autofix.ReviewInput.Review})
	}
	if cmd == "autofix" {
		return fixCommand(ctx, *dir, args, in, out)
	}
	if cmd == "describe" {
		return describeCommand(ctx, *dir, args, out, describer{autofix.CheckCodexReview, autofix.DescribeInput.Describe})
	}
	if cmd == "report" {
		return reportCommand(ctx, *dir, args, out)
	}
	if cmd == "propagate" {
		return propagateCommand(ctx, *dir, args, out)
	}
	local := socketTransport(filepath.Join(*dir, "control.sock"))
	defer local.CloseIdleConnections()
	return queueCommand(ctx, local, cmd, args, in, out)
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
			return errors.New("usage: crq-v3 status --suggestions [REPO]")
		}
		return send(ctx, link, "GET", path, nil, out)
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
	const usage = "usage: crq-v3 replay TRACE [--at TIME] [POLICY | --rule ID REPO ... | --remove ID] or replay TRACE --why REPO PR"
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
	case "hold", "unhold", "prioritize":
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
	return "", "", nil, fmt.Errorf("invalid %q command or arguments, see crq-v3 help", cmd)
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

var errRestart = errors.New("v3 writer restarting")

// A wait observes durable state. Reattach after a dropped connection, but
// never retry writes or concatenate a partial response with the new one.
func waitResponse(ctx context.Context, tr http.RoundTripper, path string, out io.Writer) error {
	again := false
	for delay := 100 * time.Millisecond; ; delay = min(2*delay, 5*time.Second) {
		var b bytes.Buffer
		err := exchange(ctx, tr, http.MethodGet, path, nil, &b)
		if err == nil {
			if !json.Valid(b.Bytes()) {
				return errors.New("invalid wait response from v3 writer")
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
		return fmt.Errorf("contact v3 writer: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusServiceUnavailable && method == http.MethodGet &&
		(req.URL.Path == "/api/wait" || req.URL.Path == "/api/agent/wait") {
		return errRestart
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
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
