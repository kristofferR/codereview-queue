package report

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/kristofferR/codereview-queue/internal/gh/summary"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Change describes the diff between the base and the observed head. It comes
// from the same live read as the comments and never enters the journal.
type Change struct {
	Base      string   `json:"base"`
	Files     int      `json:"files"`
	Additions int      `json:"additions"`
	Deletions int      `json:"deletions"`
	Paths     []File   `json:"paths,omitempty"` // the first 100
	Commits   int      `json:"commits"`
	Latest    []Commit `json:"latest,omitempty"` // oldest first
}

type File struct {
	Path      string `json:"path"`
	Kind      string `json:"kind"` // GitHub's change type, for example ADDED
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

type Commit struct {
	Head  string `json:"head"`
	Title string `json:"title"`
}

func count(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}

const (
	maxAreas   = 8
	maxCommits = 10
	maxNamed   = 5
)

func changeSection(t v3.Target, c *Change, text *v3.ChangeText) section {
	var b strings.Builder
	if text != nil {
		fmt.Fprintf(&b, "%s\n\n**Before:** %s\n\n**After:** %s\n", summary.Described, inline(text.Before), inline(text.After))
		for i, point := range text.Points {
			if i == 0 {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "- %s\n", inline(point))
		}
		if text.Seen < text.Files {
			fmt.Fprintf(&b, "\nIt saw the diff of %d of %d changed files.\n", text.Seen, text.Files)
		}
		b.WriteString("\n")
	}
	if c == nil {
		return section{"What changed", b.String()}
	}
	fmt.Fprintf(&b, "Compared with %s ([full diff](https://github.com/%s/pull/%d/files)). %s.", code(c.Base), t.Repo, t.PR, c.kinds())
	for _, list := range []struct{ kind, label string }{{"ADDED", "New"}, {"DELETED", "Removed"}, {"RENAMED", "Renamed"}} {
		var names []string
		for _, f := range c.Paths {
			if f.Kind == list.kind {
				names = append(names, code(f.Path))
			}
		}
		if n := len(names); n > maxNamed {
			names = append(names[:maxNamed:maxNamed], fmt.Sprintf("%d more", n-maxNamed))
		}
		if len(names) > 0 {
			fmt.Fprintf(&b, " %s: %s.", list.label, strings.Join(names, ", "))
		}
	}
	if len(c.Paths) > 0 {
		b.WriteString("\n\nWhere | Files | Added | Removed\n--- | --- | --- | ---\n")
		for _, a := range areas(c.Paths) {
			name := "Elsewhere"
			if a.name != "" {
				name = code(a.name)
			}
			fmt.Fprintf(&b, "%s | %d | +%d | −%d\n", name, len(a.files), a.additions, a.deletions)
		}
		if rest := c.Files - len(c.Paths); rest > 0 {
			fmt.Fprintf(&b, "\n%s not listed.\n", count(rest, "more file"))
		}
	}
	if len(c.Latest) > 0 {
		fmt.Fprintf(&b, "\n%s, newest first:\n\n", count(c.Commits, "commit"))
		for i, entry := range slices.Backward(c.Latest) {
			if len(c.Latest)-i > maxCommits {
				break
			}
			fmt.Fprintf(&b, "- %s %s\n", commit(v3.Target{Repo: t.Repo, Head: entry.Head}), inline(clip(entry.Title, 120)))
		}
		if rest := c.Commits - min(len(c.Latest), maxCommits); rest > 0 {
			fmt.Fprintf(&b, "- %s\n", count(rest, "older commit"))
		}
	}
	return section{fmt.Sprintf("What changed · %s, +%d −%d", count(c.Files, "file"), c.Additions, c.Deletions), b.String()}
}

func (c *Change) kinds() string {
	var tests, docs int
	for _, f := range c.Paths {
		switch {
		case isTest(f.Path):
			tests++
		case isDoc(f.Path):
			docs++
		}
	}
	parts := []string{}
	if n := len(c.Paths) - tests - docs; n > 0 {
		parts = append(parts, count(n, "source file"))
	}
	if tests > 0 {
		parts = append(parts, count(tests, "test file"))
	}
	if docs > 0 {
		parts = append(parts, count(docs, "doc"))
	}
	if c.Files == 0 {
		return "The commits add up to no change"
	}
	if len(parts) == 0 {
		return "No file list available"
	}
	if tests == 0 && len(c.Paths) == c.Files {
		parts = append(parts, "no test changes")
	}
	return "Touches " + strings.Join(parts, ", ")
}

func isTest(name string) bool {
	for _, dir := range strings.Split(path.Dir(name), "/") {
		switch strings.ToLower(dir) {
		case "test", "tests", "__tests__", "testdata", "spec", "specs":
			return true
		}
	}
	base := strings.ToLower(path.Base(name))
	return strings.HasPrefix(base, "test_") || strings.Contains(base, "_test.") ||
		strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") || strings.HasSuffix(base, "tests.swift")
}

func isDoc(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".md", ".mdx", ".rst", ".txt":
		return true
	}
	return strings.HasPrefix(name, "docs/")
}

type area struct {
	name                 string // a file, a directory ending in a slash, or empty for the rest
	files                []File
	additions, deletions int
}

// areas groups the files by directory. It keeps splitting the area with the
// most changed lines, so one large top directory does not hide everything.
func areas(files []File) []area {
	split := func(prefix string, files []File) []area {
		byName := map[string]*area{}
		for _, f := range files {
			rest := strings.TrimPrefix(f.Path, prefix)
			dir, _, nested := strings.Cut(rest, "/")
			name := prefix + dir
			if nested {
				name += "/"
			}
			if byName[name] == nil {
				byName[name] = &area{name: name}
			}
			a := byName[name]
			a.files, a.additions, a.deletions = append(a.files, f), a.additions+f.Additions, a.deletions+f.Deletions
		}
		var out []area
		for _, a := range byName {
			out = append(out, *a)
		}
		return out
	}
	list := split("", files)
	for grown := true; grown; {
		grown = false
		slices.SortFunc(list, func(a, b area) int {
			return cmp.Or(cmp.Compare(b.additions+b.deletions, a.additions+a.deletions), strings.Compare(a.name, b.name))
		})
		for i, a := range list {
			if !strings.HasSuffix(a.name, "/") || len(a.files) == 1 {
				continue
			}
			if parts := split(a.name, a.files); len(parts) == 1 || len(list)-1+len(parts) <= maxAreas {
				list, grown = slices.Replace(list, i, i+1, parts...), true
				break
			}
		}
	}
	if len(list) > maxAreas {
		var rest area
		for _, a := range list[maxAreas-1:] {
			rest.files = append(rest.files, a.files...)
			rest.additions, rest.deletions = rest.additions+a.additions, rest.deletions+a.deletions
		}
		list = append(list[:maxAreas-1], rest)
	}
	return list
}
