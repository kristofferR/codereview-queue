package report

import (
	"cmp"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// An issue is one open problem, with every bot that reported it.
type issue struct {
	title, path string
	line        int
	earlier     bool // filed on a commit before the current one
	severity    string
	reports     []reported
}

type reported struct {
	reviewer, url, title string
	vague                bool // the bot gave no real title
	id, text             string
	at                   time.Time
}

const maxReports = 4 // links per entry, one problem can come back often

const earlierHead = "Earlier head · "

// issues merges the open findings of all reviewers. Findings that only a
// local worker reported stay private, so return how many there were.
func issues(d v3.Decision, job *v3.Job, policy v3.Policy) (list []issue, private int) {
	type origin struct {
		reviewer, severity, text string
		at                       time.Time
	}
	from := map[v3.Finding]origin{}
	for i := range job.History {
		r := &job.History[i]
		if !published(r) {
			continue
		}
		o := origin{reviewer: r.Reviewer, at: r.Observed}
		if len(r.Findings) == 1 { // then the text is about nothing else
			o.severity, o.text = dialect.SeverityFor(strings.ToLower(policy.Reviewers[r.Reviewer].Login), r.Body), r.Body
		}
		for _, f := range r.Findings {
			if first := from[f].at; !first.IsZero() && first.Before(o.at) {
				o.at = first
			}
			from[f] = o
		}
	}
	for _, f := range d.Findings {
		o, ok := from[f]
		if !ok {
			private++
			continue
		}
		title, earlier := strings.CutPrefix(f.Title, earlierHead)
		next := issue{title: findingTitle(title), path: f.Path, line: f.Line, earlier: earlier, severity: o.severity,
			reports: []reported{{reviewer: o.reviewer, url: Source(d.Pull.Target, f.URL), title: findingTitle(title), vague: vague(title), id: f.ID, text: o.text, at: o.at}}}
		if i := slices.IndexFunc(list, next.same); i >= 0 {
			list[i].merge(next)
			continue
		}
		list = append(list, next)
	}
	slices.SortStableFunc(list, func(a, b issue) int {
		return cmp.Or(cmp.Compare(dialect.RankSeverity(b.severity), dialect.RankSeverity(a.severity)),
			strings.Compare(a.path, b.path), cmp.Compare(a.line, b.line))
	})
	return list, private
}

// Finding is one open problem on a page, with every report of it.
type Finding struct {
	Report
	Severity string `json:"severity,omitempty"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	// Earlier says it was filed on a commit before the current one.
	Earlier bool     `json:"earlier,omitempty"`
	Also    []Report `json:"also,omitempty"`
}

type Report struct {
	ID       string    `json:"id"`
	Reviewer string    `json:"reviewer"`
	Title    string    `json:"title"`
	URL      string    `json:"url,omitempty"`
	At       time.Time `json:"at,omitzero"`
	// Text is what the bot wrote, when that is about this one problem.
	Text string `json:"text,omitempty"`
	// Thread says it is a review thread, which GitHub can close.
	Thread bool `json:"thread,omitempty"`
}

const maxFindingText = 8 << 10

// Findings lists the open findings as the public report does. It also has the
// ones only a local review reported, because its reader is the operator.
func Findings(d v3.Decision, job *v3.Job, policy v3.Policy) []Finding {
	list, _ := issues(d, job, policy)
	out := make([]Finding, 0, len(list))
	seen := map[string]bool{}
	for _, i := range list {
		f := Finding{Path: inRepository(i.path), Line: i.line, Earlier: i.earlier}
		if i.severity != dialect.SeverityUnknown {
			f.Severity = i.severity
		}
		for n, r := range i.reports {
			next := Report{ID: r.id, Reviewer: r.reviewer, Title: r.title, URL: r.url, At: r.at, Thread: strings.HasPrefix(r.id, "thread:")}
			if len(r.text) <= maxFindingText {
				next.Text = r.text
			}
			if seen[r.id] = true; n == 0 {
				next.Title, f.Report = i.title, next
			} else {
				f.Also = append(f.Also, next)
			}
		}
		out = append(out, f)
	}
	local := map[string]string{}
	for _, r := range job.History {
		for _, f := range r.Findings {
			local[f.ID] = r.Reviewer
		}
	}
	for _, f := range d.Findings {
		if !seen[f.ID] {
			out = append(out, Finding{Report: Report{ID: f.ID, Reviewer: local[f.ID], Title: findingTitle(f.Title)}, Path: inRepository(f.Path), Line: f.Line})
		}
	}
	return out
}

// inRepository leaves out a path that a local reviewer gave from its own
// machine.
func inRepository(path string) string {
	if !fs.ValidPath(path) || strings.Contains(path, `\`) || len(path) > 1 && path[1] == ':' {
		return ""
	}
	return path
}

// same recognizes a repeat only within one file. One bot repeats itself
// across commits under the same title. Two bots word the same problem so
// differently that the exact line is the better sign: in five live journals,
// every readable pair on one line was one problem. Close by, also ask for
// similar words. Each wording stays visible either way.
func (next issue) same(old issue) bool {
	if next.path == "" || next.path != old.path {
		return false
	}
	if strings.EqualFold(next.title, old.title) && (next.line == old.line || next.earlier != old.earlier) {
		return true
	}
	if slices.ContainsFunc(old.reports, func(r reported) bool { return r.reviewer == next.reports[0].reviewer }) ||
		next.line == 0 || old.line == 0 {
		return false
	}
	// An outdated thread keeps the line it had on its own commit.
	return next.line == old.line && next.earlier == old.earlier || max(next.line-old.line, old.line-next.line) <= 5 && alike(next.title, old.title)
}

func (i *issue) merge(next issue) {
	i.reports = append(i.reports, next.reports...)
	i.severity = dialect.FloorSeverity(i.severity, next.severity)
	if i.earlier && !next.earlier {
		i.line, i.earlier = next.line, false
	}
	if i.reports[0].vague && !next.reports[0].vague {
		i.title = next.title
	}
}

var word = regexp.MustCompile(`[a-z0-9]{4,}`)

func alike(a, b string) bool {
	words := func(s string) map[string]bool {
		set := map[string]bool{}
		for _, w := range word.FindAllString(strings.ToLower(s), -1) {
			set[w] = true
		}
		return set
	}
	x, y := words(a), words(b)
	shared := 0
	for w := range x {
		if y[w] {
			shared++
		}
	}
	return shared >= 2 && 2*shared >= min(len(x), len(y))
}

var tag = regexp.MustCompile(`<[^>]*>`)

// Some bots open with an icon and a severity instead of a title.
func findingTitle(s string) string {
	s = strings.Join(strings.Fields(tag.ReplaceAllString(s, " ")), " ")
	if vague(s) {
		s = strings.TrimSpace(s + " finding")
	}
	return clip(s, 160)
}

func vague(s string) bool { return len(strings.Fields(tag.ReplaceAllString(s, " "))) < 2 }

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

func (i issue) String() string {
	var b strings.Builder
	switch dialect.RankSeverity(i.severity) {
	case dialect.RankSeverity(dialect.SeverityCritical), dialect.RankSeverity(dialect.SeverityMajor):
		fmt.Fprintf(&b, "**%s** · ", inline(i.severity))
	}
	b.WriteString(inline(i.title))
	if i.path != "" {
		location := i.path
		if i.line > 0 {
			location += fmt.Sprintf(":%d", i.line)
		}
		b.WriteString(" · " + code(location))
	}
	if i.earlier {
		b.WriteString(" · from an earlier commit")
	}
	for n, r := range i.reports {
		if n == maxReports {
			fmt.Fprintf(&b, " and %d more", len(i.reports)-n)
			break
		}
		sep := " · "
		if n > 0 {
			sep = ", also "
		}
		name := title(r.reviewer)
		if r.url != "" {
			name = "[" + name + "](" + r.url + ")"
		}
		b.WriteString(sep + name)
		if !r.vague && !strings.EqualFold(r.title, i.title) {
			b.WriteString(" as “" + inline(r.title) + "”")
		}
	}
	return b.String()
}
