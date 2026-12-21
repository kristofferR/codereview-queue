// Package report renders the v3 decision and proposes changes to a single
// GitHub issue comment. It has no credentials, transport or write path.
package report

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh/summary"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

const (
	marker = summary.Marker
	// Leave room for the marker and an explicit overflow notice. Never cut
	// the Markdown in the middle of a finding, UTF-8 sequence or details tag.
	bodyLimit = 60_000
)

// Adjust changes a decision before it is rendered, for what only the writer
// knows and the journal does not hold.
type Adjust func(*v3.Decision)

func decide(s *v3.State, repo string, pr int, now time.Time, adjust []Adjust) (v3.Decision, error) {
	d, err := s.Why(repo, pr, now)
	if err != nil {
		return d, err
	}
	for _, f := range adjust {
		f(&d)
	}
	return d, nil
}

// Summary renders an advisory comment. Its text is stable while the decision
// and evidence stay the same, even as the clock advances.
func Summary(s *v3.State, repo string, pr int, now time.Time, adjust ...Adjust) (string, error) {
	d, err := decide(s, repo, pr, now, adjust)
	if err != nil {
		return "", err
	}
	text, _ := render(d, s.Jobs[d.Pull.Key()], "", false)
	return text, nil
}

func render(d v3.Decision, job *v3.Job, prologue string, publish bool) (string, bool) {
	p := d.Pull
	var b strings.Builder
	reason := d.Reason
	if d.Hold != "" {
		reason = "review on hold"
	} else if d.Work != nil && !d.Work.Acknowledged {
		reason = "local fix " + d.Work.Phase + ", waiting for reconciliation"
	}
	fmt.Fprintf(&b, "## Review status · %s\n\n**%s**", commit(p.Target), inline(d.Action))
	if !publish {
		fmt.Fprintf(&b, " · %s", inline(reason))
	}
	fmt.Fprintf(&b, "\n\nMerge gate · %s", inline(cmp.Or(p.Merge, "unknown")))
	if !publish && p.Reason != "" && p.Reason != d.Reason {
		fmt.Fprintf(&b, " · %s", inline(p.Reason))
	}
	if d.RestackOnto != nil {
		fmt.Fprintf(&b, "\n\nRestack onto [#%d](https://github.com/%s/pull/%d) at %s.",
			d.RestackOnto.PR, p.Repo, d.RestackOnto.PR, commit(*d.RestackOnto))
	}
	if len(p.Checks) > 0 {
		passed := 0
		for _, c := range p.Checks {
			if c.Outcome() == "pass" {
				passed++
			}
		}
		fmt.Fprintf(&b, "\n\n### Checks (%d/%d passed)\n", passed, len(p.Checks))
		for _, c := range p.Checks {
			if c.Outcome() != "pass" {
				fmt.Fprintf(&b, "\n- %s · %s", inline(c.Name), inline(c.Outcome()))
				if b.Len() > bodyLimit {
					break
				}
			}
		}
		for _, retry := range d.RetryChecks {
			fmt.Fprintf(&b, "\n- Suggested rerun · %s (rule %s)", inline(retry.Name), inline(retry.Rule))
			if b.Len() > bodyLimit {
				break
			}
		}
	}
	if len(d.SuggestedChecks) > 0 {
		b.WriteString("\n\n### Suggested checks for this change\n")
		if d.SuggestedChecks[0].Reason == "incomplete_diff" {
			b.WriteString("\nFile list incomplete. Showing all checks suggested by matching rules.\n")
		}
		unseen := 0
		for _, c := range d.SuggestedChecks {
			if publish && c.State == "not_seen" {
				// A private rule can name a check not yet visible on GitHub.
				unseen++
				continue
			}
			fmt.Fprintf(&b, "\n- %s (%s) · %s", inline(c.Name), inline(c.AppSlug), inline(strings.ReplaceAll(c.State, "_", " ")))
			if b.Len() > bodyLimit {
				break
			}
		}
		if unseen > 0 {
			fmt.Fprintf(&b, "\n- Suggested checks with no result yet · %d", unseen)
		}
	}
	if d.Deadline != nil {
		fmt.Fprintf(&b, "\n\nDefault review deadline · %s", d.Deadline.UTC().Format(time.RFC3339))
	}
	if !d.ConfirmationAfter.IsZero() {
		fmt.Fprintf(&b, "\n\nConfirmation requires fresh answers after %s.", d.ConfirmationAfter.UTC().Format(time.RFC3339))
	}
	if len(d.Reviewers) > 0 {
		b.WriteString("\n\nReviewer | Stage | Policy | Status | Rule\n--- | --- | --- | --- | ---\n")
		for _, r := range d.Reviewers {
			mode, status := r.Mode, r.Status
			if r.NoDeadline {
				mode += " (no deadline)"
			} else if r.OnTimeout != "" && (r.Mode == "required" || r.Status == "skipped") {
				mode = "required (" + string(r.OnTimeout) + " on timeout)"
			} else if r.MustAnswer {
				mode += " (must answer)"
			}
			if r.Deadline != nil {
				mode += " · " + r.Deadline.UTC().Format(time.RFC3339)
			}
			if !publish && r.Reason != "" {
				status += " · " + r.Reason
			}
			if !publish && r.Notice != nil {
				status += " · Unconfirmed notice · " + r.Notice.Message
			}
			fmt.Fprintf(&b, "%s | %d | %s | %s | %s\n", inline(r.Name), r.Stage, inline(mode), inline(status), inline(r.Rule))
			if b.Len() > bodyLimit {
				break
			}
		}
	}

	fmt.Fprintf(&b, "\n\n### Open findings (%d)\n\n", len(d.Findings))
	authors := map[v3.Finding]string{}
	for _, review := range job.History {
		if publish && !published(&review) {
			continue
		}
		for _, f := range review.Findings {
			authors[f] = review.Reviewer
		}
	}
	for _, f := range d.Findings {
		if publish && authors[f] == "" {
			continue
		}
		fmt.Fprintf(&b, "- **%s** · %s", inline(authors[f]), inline(f.Title))
		if f.Path != "" {
			fmt.Fprintf(&b, " · %s", inline(f.Path))
			if f.Line > 0 {
				fmt.Fprintf(&b, ":%d", f.Line)
			}
		}
		fmt.Fprintln(&b, source(p.Target, f.URL))
		if b.Len() > bodyLimit {
			break
		}
	}
	if !publish && len(d.Resolutions) > 0 {
		b.WriteString("\n### Dismissals\n")
		for _, r := range d.Resolutions {
			fmt.Fprintf(&b, "\n- %s · %s · %s", commit(r.Target), inline(r.ID), inline(r.Reason))
			if b.Len() > bodyLimit {
				break
			}
		}
	}
	if b.Len() > bodyLimit {
		b.Reset()
		fmt.Fprintf(&b, "## Review status · %s\n\n**%s** · %d reviewers · %d open findings\n", commit(p.Target), inline(d.Action), len(d.Reviewers), len(d.Findings))
	} else if archive(&b, job, publish) {
		return summary.Stamp(p.Key(), prologue, b.String()), true
	}
	b.WriteString("\n\n**Summary incomplete.** The full record exceeds the comment budget. Check the journal for all evidence. Original comments must stay visible.")
	return summary.Stamp(p.Key(), prologue, b.String()), false
}

func commit(t v3.Target) string {
	return fmt.Sprintf("[`%s`](https://github.com/%s/commit/%s)", t.Head[:min(12, len(t.Head))], t.Repo, t.Head)
}

var anchor = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

// Only link fragments on this exact PR. A finding from a worker may contain
// an arbitrary URL, including Markdown delimiters or a different repository.
func source(t v3.Target, raw string) string {
	base := fmt.Sprintf("https://github.com/%s/pull/%d", t.Repo, t.PR)
	u, fragment, found := strings.Cut(raw, "#")
	if found && strings.EqualFold(u, base) && anchor.MatchString(fragment) {
		return " · [source](" + base + "#" + fragment + ")"
	}
	return ""
}

func inline(s string) string {
	var b strings.Builder
	for _, r := range strings.Join(strings.Fields(s), " ") {
		if b.Len() > bodyLimit {
			break // render replaces the whole over-limit section
		}
		switch {
		case r == '@':
			b.WriteString("&#64;\u200b")
		case strings.ContainsRune("&<>#|[]()\\`*_~!:", r):
			fmt.Fprintf(&b, "&#%d;", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Worker reports and local rulings may contain private diagnostics. Only
// carry forward evidence already published on this pull request.
func published(r *v3.Review) bool {
	return r.Handoff == 0 && (r.CommentID > 0 || source(r.Target, r.URL) != "")
}

func archive(b *strings.Builder, job *v3.Job, publish bool) bool {
	var reviews []*v3.Review
	last := map[int64]*v3.Review{}
	for i := range job.History {
		r := &job.History[i]
		if publish && !published(r) {
			continue
		}
		if r.CommentID > 0 {
			old := last[r.CommentID]
			last[r.CommentID] = r
			if old != nil && old.Request == r.Request && old.Result == r.Result && old.Body == r.Body {
				continue
			}
		}
		if r.Body != "" {
			reviews = append(reviews, r)
		}
	}
	slices.SortStableFunc(reviews, func(a, b *v3.Review) int {
		return cmp.Or(cmp.Compare(job.Rounds[b.Head].Sequence, job.Rounds[a.Head].Sequence), strings.Compare(a.Reviewer, b.Reviewer))
	})
	for len(reviews) > 0 {
		first := reviews[0]
		var section strings.Builder
		fmt.Fprintf(&section, "\n\n<details>\n<summary>%s · %s</summary>\n\n%s\n", inline(first.Reviewer), first.Head, commit(first.Target))
		for len(reviews) > 0 && reviews[0].Request == first.Request {
			r := reviews[0]
			if b.Len()+section.Len()+len(r.Body) > bodyLimit {
				return false
			}
			fmt.Fprintf(&section, "\n%s · %s%s\n\n<pre><code>%s</code></pre>\n", r.Observed.UTC().Format(time.RFC3339), inline(r.Result), source(r.Target, r.URL), summary.Archived(r.Body))
			reviews = reviews[1:]
		}
		section.WriteString("\n</details>")
		if b.Len()+section.Len() > bodyLimit {
			return false
		}
		b.WriteString(section.String())
	}
	return true
}
