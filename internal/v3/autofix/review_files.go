package autofix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// NotShown is a changed file that the model did not get to see. Binary files
// and generated lockfiles are only listed. A text change that is missing
// rules out a clean review.
type NotShown struct {
	Path        string `json:"path"`
	Reason      string `json:"reason"`
	BlocksClean bool   `json:"blocks_clean,omitempty"`
}

var lockfiles = map[string]bool{
	"bun.lock": true, "bun.lockb": true, "cargo.lock": true, "composer.lock": true, "deno.lock": true, "flake.lock": true,
	"gemfile.lock": true, "go.sum": true, "gradle.lockfile": true, "mix.lock": true, "npm-shrinkwrap.json": true,
	"package-lock.json": true, "package.resolved": true, "packages.lock.json": true, "pdm.lock": true, "pipfile.lock": true,
	"pnpm-lock.yaml": true, "podfile.lock": true, "poetry.lock": true, "pubspec.lock": true, "uv.lock": true, "yarn.lock": true,
}

// mayHoldSecrets recognizes files that usually store credentials. Code,
// scripts and documentation about secrets are not among them.
func mayHoldSecrets(name string) bool {
	name = strings.ToLower(name)
	base, ext := path.Base(name), path.Ext(name)
	switch ext {
	case ".example", ".sample", ".template", ".pub":
		return false
	case ".env", ".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".ppk", ".kdbx", ".gpg":
		return true
	}
	switch base {
	case ".netrc", ".npmrc", ".pypirc", ".pgpass", ".my.cnf", ".s3cfg", ".htpasswd", ".dockercfg", "kubeconfig", "auth.json":
		return true
	case "config", "config.json":
		if dir := path.Base(path.Dir(name)); dir == ".docker" || dir == ".kube" {
			return true
		}
	}
	for _, prefix := range []string{".env", "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519"} {
		if strings.HasPrefix(base, prefix) {
			return true
		}
	}
	if strings.Contains(base, ".tfstate") || strings.Contains(base, ".tfvars") { // Terraform, with its backups
		return true
	}
	switch ext {
	case ".md", ".markdown", ".mdx", ".rst", ".adoc", ".sh", ".bash", ".zsh", ".fish", ".ps1", ".bat", ".cjs", ".cts", ".tf", ".astro":
		return false
	}
	return !codeFile(name) && (strings.Contains(name, "credential") || strings.Contains(name, "secret"))
}

// reviewFile has either the complete text before and after, or a diff.
type reviewFile struct {
	ID         int    `json:"file"`
	Path       string `json:"path"`
	BeforeMode string `json:"before_mode"`
	AfterMode  string `json:"after_mode"`
	Before     string `json:"before,omitempty"`
	After      string `json:"after,omitempty"`
	Diff       string `json:"diff,omitempty"`

	ids   [2]string
	size  int    // encoded
	seen  []span // lines of the new version that the model gets
	steps int    // of diffContext that were tried
}

type span struct{ from, to int }

const noBlob = "0000000000000000000000000000000000000000"

var reviewChange = regexp.MustCompile(`^:(000000|100644|100755|120000|160000) (000000|100644|100755|120000|160000) ([0-9a-f]{40}) ([0-9a-f]{40}) [ADMT]$`)

// readChanges sorts every changed file into what the model can read and what
// it cannot, and reads the text of the first kind.
func (g objectGit) readChanges(ctx context.Context, delta string) ([]reviewFile, []NotShown, error) {
	rows := strings.Split(delta, "\x00")
	if len(rows) < 3 || len(rows)%2 != 1 || rows[len(rows)-1] != "" {
		return nil, nil, errors.New("review needs at least one changed file")
	}
	var files []reviewFile
	var missing []NotShown
	for i := 0; i+1 < len(rows); i += 2 {
		m, name := reviewChange.FindStringSubmatch(rows[i]), rows[i+1]
		if m == nil {
			return nil, nil, errors.New("review found an unknown kind of change")
		}
		f := reviewFile{ID: len(files) + 1, Path: name, BeforeMode: m[1], AfterMode: m[2], ids: [2]string{m[3], m[4]}}
		reason, blocks := "", true
		switch {
		case !utf8.ValidString(name):
			f.Path, reason = strings.ToValidUTF8(name, "?"), "file name is not UTF-8"
		case lockfiles[strings.ToLower(path.Base(name))] && regular(f.BeforeMode) && regular(f.AfterMode):
			reason, blocks = "generated lockfile", false
		case mayHoldSecrets(name):
			reason = "name suggests that it holds secrets"
		default:
			var err error
			if reason, blocks, err = g.readText(ctx, &f); err != nil {
				return nil, nil, err
			}
		}
		if reason != "" {
			missing = append(missing, NotShown{f.Path, reason, blocks})
			continue
		}
		files = append(files, f)
	}
	return files, missing, nil
}

// regular is false for a symlink and a submodule.
func regular(mode string) bool { return mode != "120000" && mode != "160000" }

// readText looks at both sides before it decides, because a text that turned
// into something else is a text change that the model has to know about.
func (g objectGit) readText(ctx context.Context, f *reviewFile) (reason string, blocks bool, err error) {
	var binary, text, foreign, large bool
	for i, dst := range []*string{&f.Before, &f.After} {
		id := f.ids[i]
		if id == noBlob {
			continue
		}
		if []string{f.BeforeMode, f.AfterMode}[i] == "160000" {
			*dst, text = "Subproject commit "+id+"\n", true // as Git shows a submodule
			f.ids[i] = noBlob
			continue
		}
		got, err := g.git(ctx, "", "cat-file", "blob", id)
		partial := errors.Is(err, errOutputLimit)
		if err != nil && !partial {
			return "", false, fmt.Errorf("read %s: %w", f.Path, err)
		}
		switch {
		case strings.HasPrefix(got, "\xff\xfe"), strings.HasPrefix(got, "\xfe\xff"): // UTF-16
			foreign = true
		case strings.IndexByte(got, 0) >= 0:
			binary = true
		case partial:
			text, large = true, true
		case !utf8.ValidString(got):
			foreign = true
		case got != "":
			*dst, text = got, true
		}
	}
	switch {
	case (binary || foreign || large) && f.modeOnly():
		f.dropText()
	case foreign:
		return "text is not UTF-8", true, nil
	case binary && text:
		return mixedText, true, nil
	case binary:
		return "binary", false, nil
	}
	if n := lineCount(f.After); n > 0 {
		f.seen = []span{{1, n}}
	}
	if f.size = len(encode(f)); large || f.size > maxReviewData {
		reason, err := g.readLarge(ctx, f)
		return reason, true, err
	}
	return "", false, nil
}

const (
	tooLarge  = "too large"
	mixedText = "changed between text and binary"
)

// readLarge handles a file that cannot be sent whole, even alone. A small
// change in it can still be shown.
func (g objectGit) readLarge(ctx context.Context, f *reviewFile) (reason string, err error) {
	f.Before, f.After = "", ""
	if f.modeOnly() {
		f.dropText()
		return "", nil
	}
	for f.steps < len(diffContext) {
		raw, err := g.diff(ctx, f, diffContext[f.steps])
		f.steps++
		switch {
		case errors.Is(err, errOutputLimit):
			continue
		case err != nil:
			return "", err
		case raw == "", strings.Contains(raw, "\nBinary files "): // Git gives up on huge files
			return tooLarge, nil
		case !utf8.ValidString(raw):
			return "text is not UTF-8", nil
		case strings.IndexByte(raw, 0) >= 0: // beyond what readText saw
			return mixedText, nil
		}
		if next := numbered(*f, raw); next.size <= maxReviewData {
			*f = next
			return "", nil
		}
	}
	return tooLarge, nil
}

func (f *reviewFile) modeOnly() bool { return f.ids[0] == f.ids[1] && f.ids[0] != noBlob }

// dropText leaves only the fact that the mode changed.
func (f *reviewFile) dropText() {
	f.Before, f.After, f.seen, f.Diff = "", "", nil, "Only the mode changed.\n"
	f.size, f.steps = len(encode(f)), len(diffContext)
}

func lineCount(text string) int {
	n := strings.Count(text, "\n")
	if text != "" && !strings.HasSuffix(text, "\n") {
		n++
	}
	return n
}

// encode leaves <, > and & alone, since code is full of them.
func encode(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v) // plain structs of strings and numbers
	return b.Bytes()
}

var hunk = regexp.MustCompile(`^@@ -[0-9]+(?:,[0-9]+)? \+([0-9]+)(?:,([0-9]+))? @@`)

// Lines around each change. The second value is for when the first does not
// save enough room.
var diffContext = []int{40, 10}

func (g objectGit) diff(ctx context.Context, f *reviewFile, lines int) (string, error) {
	if f.ids[0] == noBlob || f.ids[1] == noBlob {
		return "", nil // one side is all there is
	}
	raw, err := g.git(ctx, "", "diff", "--no-color", "--no-ext-diff", "--no-textconv", "-U"+strconv.Itoa(lines), f.ids[0], f.ids[1])
	if err != nil {
		return "", fmt.Errorf("compare %s: %w", f.Path, err)
	}
	return raw, nil
}

// shorten replaces the complete text by the changed parts and the lines
// around them, or a diff by one with fewer such lines, if that is shorter.
func (g objectGit) shorten(ctx context.Context, f *reviewFile) error {
	if f.modeOnly() {
		f.dropText()
		return nil
	}
	raw, err := g.diff(ctx, f, diffContext[f.steps])
	f.steps++
	if raw == "" || err != nil {
		return err
	}
	if next := numbered(*f, raw); next.size < f.size {
		*f = next
	}
	return nil
}

// numbered gives each line its number in the new version, so that a finding
// can point at one the model was shown. Only a hunk header starts with an at
// sign, because Git puts a sign in front of every line of content.
func numbered(f reviewFile, raw string) reviewFile {
	f.Before, f.After, f.seen = "", "", nil
	var b strings.Builder
	line := 0
	for text := range strings.Lines(raw) {
		m := hunk.FindStringSubmatch(text)
		switch {
		case m != nil:
			from, _ := strconv.Atoi(m[1])
			count := 1
			if m[2] != "" {
				count, _ = strconv.Atoi(m[2])
			}
			if count > 0 {
				f.seen = append(f.seen, span{from, from + count - 1})
			}
			line = max(from, 1)
			b.WriteString("...\n")
		case line == 0: // the header names blobs, not files
		case text[0] == ' ' || text[0] == '+':
			fmt.Fprintf(&b, "%d %s", line, text)
			line++
		default:
			b.WriteString("  " + text)
		}
	}
	f.Diff = b.String()
	f.size = len(encode(f))
	return f
}
