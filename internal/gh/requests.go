package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Request accounting answers "what is spending the quota" from counts rather
// than from traffic volume and error logs. The account's REST allowance is
// shared by every agent and daemon, and when it ran dry the only evidence was
// what had failed, not what had been asked.

type callerKey struct{}

// WithCaller names who a request is made for, so the gateway can attribute what
// it forwards.
func WithCaller(ctx context.Context, caller string) context.Context {
	caller = strings.TrimSpace(caller)
	if caller == "" {
		return ctx
	}
	if len(caller) > 64 {
		caller = caller[:64]
	}
	return context.WithValue(ctx, callerKey{}, caller)
}

// Caller identifies this process to the gateway ("autoreview@host"). The crq
// command sets it at startup. Otherwise a client with request accounting
// sends its own label, so the gateway can distinguish concurrent observers.
var Caller string

// Outcomes that never reached GitHub. Everything else is the HTTP status.
const (
	outcomeCached    = "cache"   // a git object served from memory
	outcomeThrottled = "memo"    // answered from a remembered throttle
	outcomeLimited   = "limited" // refused by GitHub for an exhausted allowance
	outcomeError     = "error"   // no response at all
)

type requestKey struct {
	caller, method, route, outcome string
}

const requestLogMinutes = 60

// maxRequestKeys bounds one minute's distinct rows. Callers name themselves, so
// the bound is what keeps a misbehaving client from growing the log without end.
const maxRequestKeys = 4096

type requestLog struct {
	mu sync.Mutex
	// self labels requests nobody else is named for: the process's own.
	self    string
	since   time.Time
	minutes [requestLogMinutes]map[requestKey]int
	stamps  [requestLogMinutes]int64
	quota   map[string]QuotaSeen
	day     *requestDayLog
}

// QuotaSeen is an allowance as GitHub last reported it on a response.
type QuotaSeen struct {
	Resource  string    `json:"resource"`
	Limit     int       `json:"limit"`
	Used      int       `json:"used"`
	Remaining int       `json:"remaining"`
	Reset     time.Time `json:"reset"`
	SeenAt    time.Time `json:"seen_at"`
}

// RequestRow is one caller's use of one endpoint over the window.
type RequestRow struct {
	Caller string `json:"caller"`
	Method string `json:"method"`
	Route  string `json:"route"`
	// Counted reached GitHub and drew on the allowance. Free were answered 304:
	// a conditional request GitHub does not charge for. Local never left this
	// process — a cached git object, or a throttle answered from memory.
	Counted int `json:"counted"`
	Free    int `json:"free"`
	Local   int `json:"local"`
	// Refused were turned away by GitHub for an exhausted allowance, and Failed
	// got a 5xx or no answer. Neither is charged.
	Refused int `json:"refused,omitempty"`
	Failed  int `json:"failed,omitempty"`
	// Outcomes is the same activity by status, which is what tells a write that
	// landed (200) from one that lost its compare-and-swap (422).
	Outcomes map[string]int `json:"outcomes"`
	// Seen is the last minute it asked anything.
	Seen time.Time `json:"seen_at"`
}

func (r *RequestRow) add(outcome string, n int) {
	switch {
	case outcome == outcomeCached || outcome == outcomeThrottled:
		r.Local += n
	case outcome == strconv.Itoa(http.StatusNotModified):
		r.Free += n
	case outcome == outcomeLimited:
		r.Refused += n
	case outcome == outcomeError || strings.HasPrefix(outcome, "5"):
		r.Failed += n
	default:
		r.Counted += n
	}
}

// RequestReport is the gateway's request accounting over a recent window.
type RequestReport struct {
	// Since is when counting began. A window reaching back past it is short.
	Since   time.Time    `json:"since"`
	Window  string       `json:"window"`
	Counted int          `json:"counted"`
	Free    int          `json:"free"`
	Local   int          `json:"local"`
	Quota   []QuotaSeen  `json:"quota"`
	Rows    []RequestRow `json:"rows"`
	Day     *RequestDay  `json:"day,omitempty"`
}

// EnableRequestLog starts counting this client's requests. crq serve turns it
// on for the one client that reaches GitHub; self names the requests that
// process makes on its own account.
func (g *GitHub) EnableRequestLog(self string) {
	g.requests = &requestLog{self: self, since: time.Now(), quota: map[string]QuotaSeen{}}
	// Proxied clients consult their own recent quotas on each observation.
	// Only the gateway has the upstream traffic for a fleet report.
	if g.gatewayURL == "" {
		g.requests.day = new(requestDayLog)
	}
}

func (g *GitHub) countRequest(ctx context.Context, method, fullURL, outcome string) {
	log := g.requests
	if log == nil {
		return
	}
	caller, _ := ctx.Value(callerKey{}).(string)
	if caller == "" {
		caller = log.self
	}
	key := requestKey{caller: caller, method: method, route: requestRoute(fullURL), outcome: outcome}
	log.mu.Lock()
	defer log.mu.Unlock()
	minute := time.Now().Unix() / 60
	slot := minute % requestLogMinutes
	if log.day != nil {
		log.day.bucket(minute).record(key)
	}
	if log.stamps[slot] != minute || log.minutes[slot] == nil {
		log.stamps[slot], log.minutes[slot] = minute, map[requestKey]int{}
	}
	if _, seen := log.minutes[slot][key]; !seen && len(log.minutes[slot]) >= maxRequestKeys {
		key = requestKey{caller: "(other)", method: method, route: "(other)", outcome: outcome}
	}
	log.minutes[slot][key]++
}

// noteQuota records the allowance a response reported.
func (g *GitHub) noteQuota(header http.Header) {
	log := g.requests
	if log == nil {
		return
	}
	resource := header.Get("X-RateLimit-Resource")
	if resource == "" {
		return
	}
	number := func(name string) int {
		n, _ := strconv.Atoi(header.Get(name))
		return n
	}
	remaining, parseErr := strconv.Atoi(header.Get("X-RateLimit-Remaining"))
	seen := QuotaSeen{
		Resource: resource, Limit: number("X-RateLimit-Limit"), Used: number("X-RateLimit-Used"),
		Remaining: remaining,
	}
	if epoch, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		seen.Reset = time.Unix(epoch, 0).UTC()
	}
	log.mu.Lock()
	seen.SeenAt = time.Now().UTC()
	log.quota[resource] = seen
	if log.day != nil && parseErr == nil && remaining >= 0 {
		log.day.bucket(seen.SeenAt.Unix()/60).note(resource, remaining)
	}
	log.mu.Unlock()
}

// Requests reports what this client asked of GitHub over the last window (at
// most an hour, to the minute), busiest endpoint first.
func (g *GitHub) Requests(window time.Duration) RequestReport {
	if window <= 0 || window > requestLogMinutes*time.Minute {
		window = requestLogMinutes * time.Minute
	}
	report := RequestReport{Window: window.String(), Quota: []QuotaSeen{}, Rows: []RequestRow{}}
	log := g.requests
	if log == nil {
		return report
	}
	type rowKey struct{ caller, method, route string }
	rows := map[rowKey]*RequestRow{}
	log.mu.Lock()
	now := time.Now()
	oldest := now.Add(-window).Unix() / 60
	report.Since = log.since.UTC()
	if log.day != nil {
		report.Day = log.day.summary(log.since, now)
	}
	for slot, counts := range log.minutes {
		// The minute the window begins in is included whole: counts are kept
		// by the minute, and leaving it out reported nothing at all for a
		// window shorter than one.
		if log.stamps[slot] < oldest {
			continue
		}
		for key, n := range counts {
			id := rowKey{key.caller, key.method, key.route}
			row := rows[id]
			if row == nil {
				row = &RequestRow{Caller: key.caller, Method: key.method, Route: key.route, Outcomes: map[string]int{}}
				rows[id] = row
			}
			if at := time.Unix(log.stamps[slot]*60, 0).UTC(); at.After(row.Seen) {
				row.Seen = at
			}
			row.Outcomes[key.outcome] += n
			row.add(key.outcome, n)
		}
	}
	for _, seen := range log.quota {
		report.Quota = append(report.Quota, seen)
	}
	log.mu.Unlock()

	for _, row := range rows {
		report.Rows = append(report.Rows, *row)
		report.Counted += row.Counted
		report.Free += row.Free
		report.Local += row.Local
	}
	sort.Slice(report.Rows, func(i, j int) bool {
		a, b := report.Rows[i], report.Rows[j]
		if a.Counted != b.Counted {
			return a.Counted > b.Counted
		}
		if a.Free+a.Local != b.Free+b.Local {
			return a.Free+a.Local > b.Free+b.Local
		}
		return a.Caller+a.Method+a.Route < b.Caller+b.Method+b.Route
	})
	sort.Slice(report.Quota, func(i, j int) bool { return report.Quota[i].Resource < report.Quota[j].Resource })
	return report
}

// requestRoute reduces a URL to its endpoint: numbers, hashes and the names
// under /repos and /users become placeholders, and the query is dropped, so one
// endpoint is one row however many pull requests it was asked about.
func requestRoute(fullURL string) string {
	path := fullURL
	if u, err := url.Parse(fullURL); err == nil {
		path = u.Path
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i, part := range parts {
		switch {
		case i > 0 && i <= 2 && parts[0] == "repos":
			parts[i] = "*"
		case i == 1 && (parts[0] == "users" || parts[0] == "orgs" || parts[0] == "repositories"):
			parts[i] = "*"
		case i > 0 && parts[i-1] == "heads":
			// A ref name, and everything after it.
			return "/" + strings.Join(append(parts[:i:i], "*"), "/")
		case isNumberOrHash(part):
			parts[i] = "*"
		}
	}
	return "/" + strings.Join(parts, "/")
}

func isNumberOrHash(part string) bool {
	if part == "" {
		return false
	}
	digits := true
	for _, c := range part {
		if c < '0' || c > '9' {
			digits = false
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return digits || len(part) >= 7
}

// ServerRequests reads the request accounting of the crq serve at serverURL.
func ServerRequests(ctx context.Context, serverURL, token string, window time.Duration) (RequestReport, error) {
	g, err := NewGitHubViaServer(serverURL, token)
	if err != nil {
		return RequestReport{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoint := strings.TrimSuffix(g.gatewayURL, "/api/github") + "/api/requests"
	if window > 0 {
		endpoint += "?window=" + url.QueryEscape(window.String())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return RequestReport{}, err
	}
	g.decorate(req)
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return RequestReport{}, fmt.Errorf("reading request accounting from crq serve: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// Generous: rows are bounded per minute, not per report, and a report
	// truncated here would not parse at all.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return RequestReport{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return RequestReport{}, fmt.Errorf("crq serve answered %s for its request accounting: %s", resp.Status, snippet(body))
	}
	// A server from before the accounting has no such route and answers with
	// its dashboard page instead.
	if !strings.Contains(resp.Header.Get("Content-Type"), "json") {
		return RequestReport{}, errors.New("this crq serve keeps no request accounting; upgrade and restart it")
	}
	var report RequestReport
	if err := json.Unmarshal(body, &report); err != nil {
		return RequestReport{}, fmt.Errorf("crq serve returned request accounting this binary cannot read: %w", err)
	}
	return report, nil
}
