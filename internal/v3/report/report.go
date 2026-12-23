// Package report renders the v3 decision and proposes changes to a single
// GitHub issue comment. It has no credentials, transport or write path.
package report

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kristofferR/codereview-queue/internal/gh/summary"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

const (
	marker = summary.Marker
	// GitHub accepts 65,536 characters. Leave room for the envelope. A
	// section that does not fit is left out whole, never cut in the middle.
	bodyLimit = 60_000
	// Archived comments can be the last public copy, so they stay forever.
	// Always keep room next to them for the current state.
	archiveLimit = 36_000

	// Findings above the fold, by number and by size. More are collapsed.
	maxVisible   = 10
	visibleLimit = 12_000
	maxListed    = 60 // rows in any other list
)

// Summary renders the comment from the journal alone, without the change
// summary that needs a live read. Its text is stable while the decision and
// evidence stay the same, even as the clock advances. behalf names a person
// in the note above a model's text, or nobody.
func Summary(s *v3.State, repo string, pr int, now time.Time, behalf string) (string, error) {
	d, err := s.Why(repo, pr, now)
	if err != nil {
		return "", err
	}
	return preview(s, d, behalf), nil
}

func preview(s *v3.State, d v3.Decision, behalf string) string {
	return render(s, d, Snapshot{Behalf: behalf}, nil, automatic(s, d))
}

// automatic leaves out the comments an automatic report may not fold away. It
// does not archive them either. A person can still approve each by hand.
func automatic(s *v3.State, d v3.Decision) map[int64]v3.CleanupCandidate {
	if repo := d.Pull.Repo; s.AutoReports(repo) && !s.AutoCleanup(repo) {
		return nil
	}
	return s.CleanupCandidates(d)
}

// View identifies what Summary shows, to notice a change without reading
// GitHub. The change summary only moves along with the commit.
func View(s *v3.State, repo string, pr int, now time.Time, behalf string) (string, error) {
	body, err := Summary(s, repo, pr, now, behalf)
	return BodyDigest(body), err
}

// render never includes a hold text, a dismissal reason, a rule name, a
// worker's own notes or the free-text reason of a decision. All of those can
// hold private details. It words the public state itself instead.
func render(s *v3.State, d v3.Decision, live Snapshot, archived []summary.Block, fold map[int64]v3.CleanupCandidate) string {
	job := s.Jobs[d.Pull.Key()]
	text := job.Described()
	found, private := issues(d, job, s.Policy)
	var b strings.Builder
	fmt.Fprintf(&b, "## Review status · %s\n\n%s\n", commit(d.Pull.Target), headline(d))
	if list := blockers(d, len(found)+private, d.Unverified && !job.Unverified); len(list) > 0 {
		b.WriteString("\n- " + strings.Join(list, "\n- ") + "\n")
	}
	b.WriteString(reviewers(d, job, found))
	archive := archiveSection(archived, fold)
	room, shown := min(visibleLimit, bodyLimit-len(archive)), 0
	if len(d.Findings) > 0 {
		fmt.Fprintf(&b, "\n### Open findings (%d)\n\n", len(found)+private)
		for ; shown < min(len(found), maxVisible) && b.Len() < room; shown++ {
			fmt.Fprintf(&b, "- %s\n", found[shown])
		}
		if private > 0 {
			fmt.Fprintf(&b, "- %s from a local review, not shown here\n", count(private, "finding"))
		}
	}

	size := b.Len() + len(archive)
	for _, part := range []section{
		{fmt.Sprintf("%d more open findings", len(found)-shown), rest(found[shown:])},
		changeSection(d.Pull.Target, live.Change, text), proof(d, job), history(d, job),
	} {
		if part.body == "" {
			continue
		}
		text := details(part)
		if size+len(text) > bodyLimit {
			text = fmt.Sprintf("\n%s: left out, the report is at GitHub's size limit.\n", part.title)
		}
		size += len(text)
		b.WriteString(text)
	}
	b.WriteString(archive)
	var note string
	if text != nil && strings.Contains(b.String(), summary.Described) {
		note, _ = summary.Note(text.Model, live.Behalf) // both were checked before
	}
	return summary.Stamp(d.Pull.Key(), note, b.String())
}

// A section is collapsed. One without a body is not shown.
type section struct{ title, body string }

func details(s section) string {
	return "\n<details>\n<summary>" + s.title + "</summary>\n\n" + strings.TrimRight(s.body, "\n") + "\n\n</details>\n"
}

func rest(found []issue) string {
	var b strings.Builder
	for i, f := range found {
		if i == maxListed {
			fmt.Fprintf(&b, "- %d more\n", len(found)-i)
			break
		}
		fmt.Fprintf(&b, "- %s\n", f)
	}
	return b.String()
}

func headline(d v3.Decision) string {
	switch {
	case d.Pull.Merged:
		return "**Merged.**"
	case d.Pull.Closed:
		return "**Closed.**"
	case d.Action == "done" && slices.ContainsFunc(d.Reviewers, wentWithout):
		return "**Ready to merge.** GitHub allows the merge."
	case d.Action == "done":
		return "**Ready to merge.** The required reviews are in and GitHub allows the merge."
	case d.Pull.SkipReason != "":
		return "**Not reviewed.** Reviews are turned off for this pull request."
	case d.Pull.Draft:
		return "**Draft.** Reviews start once the pull request is ready."
	case d.Action == "fix" || len(d.Findings) > 0:
		return "**Changes needed.**"
	case d.Action == "blocked" || d.Action == "advance":
		return "**Needs a decision.**"
	case slices.ContainsFunc(d.Reviewers, func(r v3.ReviewerStatus) bool { return r.Mode == "required" && r.AnsweredHead == "" }):
		return "**Review in progress.**"
	}
	return "**Not ready to merge yet.**"
}

// blockers lists what stands between this commit and a merge, the most
// urgent first, and then the reviewers the round went on without.
func blockers(d v3.Decision, findings int, stale bool) []string {
	p := d.Pull
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	if p.Closed {
		return nil
	}
	inReview := !p.Draft && p.SkipReason == ""
	if d.Hold != "" {
		add("Reviews are on hold")
	}
	if !d.CancelledAt.IsZero() {
		add("The review round of this commit was cancelled")
	}
	if findings > 0 {
		add("%s to fix", count(findings, "open finding"))
	}
	if d.Work != nil && !d.Work.Acknowledged && !d.Work.Pushed {
		add("A fix is being prepared")
	}
	if p.Conflict {
		add("Merge conflict with %s", code(p.BaseBranch))
	}
	if stale {
		add("Waiting for the pull request below this one in the stack")
	} else if onto := d.RestackOnto; onto != nil {
		add("Needs a restack onto [#%d](https://github.com/%s/pull/%d) at %s", onto.PR, p.Repo, onto.PR, commit(*onto))
	} else if p.Behind {
		add("Behind %s", code(p.BaseBranch))
	}
	var failed, running []v3.Check
	for _, c := range p.Checks {
		switch c.State {
		case "fail":
			failed = append(failed, c)
		case "pending":
			running = append(running, c)
		}
	}
	for i, c := range failed {
		if i == 5 {
			add("%s", count(len(failed)-i, "more failed check"))
			break
		}
		add("Failed check: %s", checkLink(p.Repo, c))
	}
	var without []string
	for _, r := range d.Reviewers {
		if text := waiting(r); text != "" && wentWithout(r) {
			without = append(without, text)
		} else if text != "" && inReview {
			add("%s", text)
		}
	}
	if d.Action == "done" {
		return append(out, without...)
	}
	if len(running) > 0 {
		add("Checks are still running")
	}
	if packet := d.DecisionPacket; packet != nil && packet.Kind == "disputed_findings" {
		add("The same findings were dismissed twice, so a maintainer has to decide")
	}
	if inReview && !slices.ContainsFunc(d.Reviewers, func(r v3.ReviewerStatus) bool {
		return r.Mode == "required" || wentWithout(r)
	}) {
		add("No required reviewer is set")
	}
	if p.ReviewBlocked && p.Merge == "blocked" {
		add("GitHub does not allow the merge yet, check approvals and branch rules")
	}
	switch {
	case len(out) > 0 || !inReview:
	case p.Merge == "wait":
		add("Waiting for GitHub to confirm that it can merge")
	default:
		add("Waiting for a fresh check of this pull request")
	}
	return append(out, without...)
}

// wentWithout reports a required reviewer the round no longer waits for.
func wentWithout(r v3.ReviewerStatus) bool { return r.Status == "skipped" || r.Status == "waived" }

// waiting explains a required reviewer without an answer, or one the round
// went on without.
func waiting(r v3.ReviewerStatus) string {
	name := title(r.Name)
	switch r.Status {
	case "skipped":
		return name + " did not answer before the deadline, continuing without it"
	case "waived":
		return name + " is not available, continuing without it"
	}
	if r.Mode != "required" || r.AnsweredHead != "" {
		return ""
	}
	switch r.Status {
	case "running":
		return name + " is reviewing this commit"
	case "requested":
		return name + " was asked to review this commit"
	case "timed_out":
		return name + " did not answer before the deadline"
	case "stalled":
		return name + " has not reacted to the review request"
	case "unavailable":
		return name + " cannot review this commit"
	case "budget":
		return name + " was not asked, the review limit is reached"
	case "cooldown":
		return name + " has to wait for its review allowance"
	}
	if r.Start != "" {
		return name + " only reviews this commit when somebody starts it"
	}
	return name + " has not reviewed this commit yet"
}

func reviewers(d v3.Decision, job *v3.Job, found []issue) string {
	if len(d.Reviewers) == 0 {
		return ""
	}
	open := map[string]int{}
	for _, f := range found {
		seen := map[string]bool{}
		for _, r := range f.reports {
			if !seen[r.reviewer] {
				open[r.reviewer]++
			}
			seen[r.reviewer] = true
		}
	}
	answers := answered(d, job)
	var b strings.Builder
	b.WriteString("\nReviewer | This commit | Answered\n--- | --- | ---\n")
	for _, r := range d.Reviewers {
		name := title(r.Name)
		if r.Mode != "required" {
			name += " (optional)"
		}
		status, when := state(r, open[r.Name]), "–"
		if a, ok := answers[answerKey{d.Pull.Head, r.Name}]; ok && r.AnsweredHead == d.Pull.Head {
			when = stamp(a.at)
			if a.url != "" {
				when = "[" + when + "](" + a.url + ")"
			}
		} else if r.AnsweredHead != "" {
			when = stamp(r.ObservedAt)
		}
		fmt.Fprintf(&b, "%s | %s | %s\n", name, status, when)
	}
	return b.String()
}

func state(r v3.ReviewerStatus, open int) string {
	switch r.Status {
	case "clean":
		if open > 0 { // a thread from an earlier commit is still open
			return "🔧 " + count(open, "open finding")
		}
		return "✅ No findings"
	case "findings":
		if open > 0 {
			return "🔧 " + count(open, "open finding")
		}
		return "✅ Findings settled"
	case "answered_once":
		return "✅ Reviewed an earlier commit, asked once per pull request"
	case "running":
		return "⏳ Reviewing"
	case "requested":
		return "⏳ Asked"
	case "timed_out":
		return "⚠️ Missed the deadline"
	case "stalled":
		return "⚠️ No reaction"
	case "unavailable":
		return "⚠️ Cannot review"
	case "budget":
		return "⚠️ Review limit reached"
	case "skipped":
		return "Skipped at the deadline"
	case "waived":
		return "Not available"
	case "summary_only":
		return "Posts summaries only"
	case "cooldown":
		return "⏳ Waiting for its allowance"
	}
	if open > 0 {
		return "🔧 " + count(open, "open finding")
	}
	if r.Mode != "required" {
		return "No answer"
	}
	return "⏳ Not asked yet"
}

// proof lists what ran on this exact commit. GitHub binds every check to it.
// The same check can run twice, once for the branch and once for the PR.
func proof(d v3.Decision, job *v3.Job) section {
	var b strings.Builder
	counts := map[string]int{}
	checks := slices.Clone(d.Pull.Checks)
	rank := map[string]int{"fail": 0, "pending": 1, "pass": 2}
	slices.SortStableFunc(checks, func(a, c v3.Check) int {
		return cmp.Or(cmp.Compare(rank[a.State], rank[c.State]), cmp.Compare(len(a.PassReason), len(c.PassReason)))
	})
	var lines []string
	runs, links := map[string]int{}, map[string]string{}
	for _, c := range checks {
		icon, label := "✅", "passed"
		switch {
		case c.State == "fail":
			icon, label = "❌", "failed"
		case c.State == "pending":
			icon, label = "⏳", "running"
		case c.PassReason != "":
			icon, label = "➖", c.PassReason
		}
		counts[label]++
		key := c.Name + "\x00" + c.AppSlug + "\x00" + label
		if runs[key]++; runs[key] == 1 {
			lines = append(lines, key)
			links[key] = fmt.Sprintf("- %s %s, %s", icon, checkLink(d.Pull.Repo, c), label)
		}
	}
	for i, key := range lines {
		if i == maxListed {
			fmt.Fprintf(&b, "- %s\n", count(len(lines)-i, "more check"))
			break
		}
		b.WriteString(links[key])
		if runs[key] > 1 {
			fmt.Fprintf(&b, " in %d runs", runs[key])
		}
		b.WriteString("\n")
	}
	// The fixer only publishes a commit after the repository's validator
	// passed on it, and records that grant for this exact commit.
	if w := job.Work; w != nil && w.Pushed && w.Commit == d.Pull.Head && !w.PublishUntil.IsZero() && v3.AutomatedRunner(w.Runner) {
		b.WriteString("- ✅ crq validated this commit before pushing it\n")
		counts["passed"]++
	}
	unseen := 0
	for _, c := range d.SuggestedChecks {
		// A private rule can name a check that is not visible on GitHub.
		if c.State == "not_seen" {
			unseen++
		}
	}
	if unseen > 0 {
		fmt.Fprintf(&b, "- ⏳ %s for these files did not run here\n", count(unseen, "suggested check"))
	}
	var parts []string
	for _, label := range []string{"failed", "running", "passed", "skipped", "neutral"} {
		if n := counts[label]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, label))
		}
	}
	return section{"Checks on this commit · " + cmp.Or(strings.Join(parts, ", "), "none"), b.String()}
}

type answerKey struct{ head, reviewer string }

type answer struct {
	at       time.Time
	url      string
	findings map[string]bool
	verdict  bool // false when only GitHub's record of the submission is left
}

// answered keeps each reviewer's result per commit, across its comments. An
// answer from before a requested second look no longer speaks for this commit.
func answered(d v3.Decision, job *v3.Job) map[answerKey]answer {
	out := map[answerKey]answer{}
	for i := range job.History {
		r := &job.History[i]
		if r.Unbound || r.Result != "clean" && r.Result != "findings" || !published(r) ||
			r.Head == d.Pull.Head && !d.ConfirmationAfter.IsZero() && !startedAfter(r, d.ConfirmationAfter) {
			continue
		}
		key := answerKey{r.Head, r.Reviewer}
		a := out[key]
		if a.findings == nil {
			a.findings, a.verdict = map[string]bool{}, true
		}
		for _, f := range r.Findings {
			a.findings[f.ID] = true
		}
		// Prefer the first answer over a status comment the bot keeps editing.
		link := Source(r.Target, r.URL)
		if a.at.IsZero() || a.url == "" && link != "" || r.Observed.Before(a.at) && (link != "" || a.url == "") {
			a.at, a.url = r.Observed, link
		}
		out[key] = a
	}
	record := func(name, head string, at time.Time) {
		key := answerKey{head, name}
		if _, ok := out[key]; !ok && head != "" {
			out[key] = answer{at: at}
		}
	}
	for name, w := range job.Pull.Prior {
		record(name, w.Head, w.Observed)
		for head, at := range w.OtherHeads {
			record(name, head, at)
		}
	}
	for _, c := range job.Pull.PriorSummaries {
		record(c.Reviewer, c.Head, c.Completed)
	}
	return out
}

// startedAfter accepts only evidence that is certain to be a second look. A
// check or a comment that was already there can finish or be edited after the
// request. The engine can still accept one, and then only its time is shown.
func startedAfter(r *v3.Review, at time.Time) bool {
	start := cmp.Or(r.SummaryStartedAt, r.CheckStartedAt, r.CommentCreatedAt)
	return r.Observed.After(at) && !r.DatedSummary && (start.IsZero() || start.After(at))
}

func history(d v3.Decision, job *v3.Job) section {
	last := map[string]time.Time{}
	names := map[string]bool{}
	answers := answered(d, job)
	for key, a := range answers {
		if key.head == d.Pull.Head {
			continue
		}
		names[key.reviewer] = true
		if a.at.After(last[key.head]) {
			last[key.head] = a.at
		}
	}
	if len(last) == 0 {
		return section{}
	}
	columns := slices.Sorted(maps.Keys(names))
	heads := slices.SortedFunc(maps.Keys(last), func(a, b string) int {
		return cmp.Or(last[b].Compare(last[a]), strings.Compare(a, b))
	})
	var b strings.Builder
	b.WriteString("Commit | Last answer")
	for _, name := range columns {
		b.WriteString(" | " + title(name))
	}
	b.WriteString("\n--- | ---" + strings.Repeat(" | ---", len(columns)) + "\n")
	for i, head := range heads {
		if i == maxListed {
			break
		}
		fmt.Fprintf(&b, "%s | %s", commit(v3.Target{Repo: d.Pull.Repo, Head: head}), stamp(last[head]))
		for _, name := range columns {
			b.WriteString(" | " + answers[answerKey{head, name}].String())
		}
		b.WriteString("\n")
	}
	if n := len(heads) - maxListed; n > 0 {
		fmt.Fprintf(&b, "\n%s not listed.\n", count(n, "older commit"))
	}
	return section{"History · " + count(len(heads), "earlier commit") + " reviewed", b.String()}
}

func (a answer) String() string {
	var text string
	switch {
	case a.at.IsZero():
		return "–"
	case !a.verdict:
		return "Reviewed"
	case len(a.findings) > 0:
		text = "🔧 " + count(len(a.findings), "finding")
	default:
		text = "✅ No findings"
	}
	if a.url != "" {
		icon, words, _ := strings.Cut(text, " ")
		text = icon + " [" + words + "](" + a.url + ")"
	}
	return text
}

// archiveSection carries every published copy forward unchanged and adds
// the comments that may be cleaned up next. One that does not fit is not
// archived, and the gateway refuses to clean up anything without a copy.
func archiveSection(published []summary.Block, fold map[int64]v3.CleanupCandidate) string {
	blocks := slices.Clone(published)
	size := 0
	for _, b := range blocks {
		size += len(b.String()) + 1
	}
	for _, id := range slices.Sorted(maps.Keys(fold)) {
		r := fold[id].Review
		next := summary.Block{Payload: summary.Archived(r.Body),
			Caption: fmt.Sprintf("%s · %s · %s", title(r.Reviewer), commit(r.Target), stamp(r.Observed))}
		if slices.ContainsFunc(blocks, func(b summary.Block) bool { return b.Payload == next.Payload }) ||
			size+len(next.String())+1 > archiveLimit {
			continue
		}
		size += len(next.String()) + 1
		blocks = append(blocks, next)
	}
	if len(blocks) == 0 {
		return ""
	}
	var b strings.Builder
	for _, block := range blocks {
		b.WriteString(block.String() + "\n")
	}
	return details(section{fmt.Sprintf("Archived bot comments · %d", len(blocks)), b.String()})
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

func title(name string) string { return inline(v3.ReviewerTitle(name)) }

func commit(t v3.Target) string {
	return fmt.Sprintf("[`%s`](https://github.com/%s/commit/%s)", t.Head[:min(12, len(t.Head))], t.Repo, t.Head)
}

var (
	anchor    = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	runPath   = regexp.MustCompile(`^(?:actions/)?runs/[0-9]+(?:/job/[0-9]+)?$`)
	plainPath = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_./+:\- ]*$`)
)

// Source is raw if it links a comment on this exact pull request, or empty. A
// finding from a worker may contain an arbitrary URL, including Markdown
// delimiters or a different repository.
func Source(t v3.Target, raw string) string {
	base := fmt.Sprintf("https://github.com/%s/pull/%d", t.Repo, t.PR)
	u, fragment, found := strings.Cut(raw, "#")
	if found && strings.EqualFold(u, base) && anchor.MatchString(fragment) {
		return base + "#" + fragment
	}
	return ""
}

func checkLink(repo string, c v3.Check) string {
	name := inline(clip(c.Name, 120))
	if url := CheckURL(repo, c); url != "" {
		return "[" + name + "](" + url + ")"
	}
	return name
}

// CheckURL is where to read about a check. A status can point anywhere, so
// it is empty for anything but a run in this repository.
func CheckURL(repo string, c v3.Check) string {
	base := "https://github.com/" + repo + "/"
	if len(c.URL) > len(base) && strings.EqualFold(c.URL[:len(base)], base) {
		if run, _, _ := strings.Cut(c.URL[len(base):], "?"); runPath.MatchString(run) {
			return base + run
		}
	}
	return ""
}

// code formats a file or branch name, or escapes one that could end the span.
func code(s string) string {
	if plainPath.MatchString(s) && len(s) <= 200 {
		return "`" + s + "`"
	}
	return inline(clip(s, 200))
}

var (
	listMarker = regexp.MustCompile(`^([0-9]*)([-+.])( |$)`)
	issueKey   = regexp.MustCompile(`(?i)\b(GH-)([0-9])`)
)

// inline shows untrusted text literally. GitHub resolves mentions and issue
// numbers after decoding entities, so those need an invisible break as well.
func inline(s string) string {
	var b strings.Builder
	for _, r := range strings.Join(strings.Fields(s), " ") {
		switch {
		case r == '@' || r == '#':
			fmt.Fprintf(&b, "&#%d;\u200b", r)
		case strings.ContainsRune("&<>|[]()\\`*_~!:", r):
			fmt.Fprintf(&b, "&#%d;", r)
		default:
			b.WriteRune(r)
		}
	}
	out := listMarker.ReplaceAllStringFunc(b.String(), func(m string) string {
		return strings.NewReplacer("-", "&#45;", "+", "&#43;", ".", "&#46;").Replace(m)
	})
	out = issueKey.ReplaceAllString(out, "$1\u200b$2")
	return strings.ReplaceAll(out, "www.", "www&#46;") // a bare host name
}

// Worker reports and local rulings may contain private diagnostics. Only
// carry forward evidence already published on this pull request.
func published(r *v3.Review) bool {
	return r.Handoff == 0 && (r.CommentID > 0 || r.CheckID != "" || Source(r.Target, r.URL) != "")
}

// Sentence turns one of crq's short reasons into one.
func Sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	first, size := utf8.DecodeRuneInString(s)
	s = string(unicode.ToUpper(first)) + s[size:]
	if !strings.ContainsAny(s[len(s)-1:], ".?!") {
		s += "."
	}
	return s
}
