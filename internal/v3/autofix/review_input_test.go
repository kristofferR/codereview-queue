package autofix

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func TestReviewReadsOnlyCommittedBranchChanges(t *testing.T) {
	s := newStackFixture(t)
	s.git("", "config", "remote.origin.url", "git@github.com:O/R.git")
	before := s.file("100644", "a.go", "base\n") + s.file("100644", "old.go", "retired\n")
	fork := s.commit(before)
	base := s.commit(before+s.file("100644", "main.go", "unrelated base work\n"), fork)
	head := s.commit(s.file("100755", "a.go", "edited\nline two")+s.file("100644", "new file.go", "new\n"), fork)
	// A worktree can have a different HEAD and uncommitted content.
	dir := filepath.Join(t.TempDir(), "dirty source")
	s.git("", "worktree", "add", "--detach", dir, base)
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("private scratch"), 0600); err != nil {
		t.Fatal(err)
	}
	input, err := PrepareReview(t.Context(), dir, "o/r", base, head)
	if err != nil {
		t.Fatal(err)
	}
	scope := input.Scope()
	if scope.Base != base || scope.Head != head || scope.MergeBase != fork || len(scope.Digest) != 64 ||
		!slices.Equal(scope.Files, []string{"a.go", "new file.go", "old.go"}) || !reflect.DeepEqual(input.seen, [][]span{{{1, 2}}, {{1, 1}}, nil}) {
		t.Fatalf("wrong branch scope: %+v %v", scope, input.seen)
	}
	scope.Files[0] = "other.go"
	again, err := PrepareReview(t.Context(), dir, "o/r", base, head, v3.Dismissal{Title: "Overflow", Path: "a.go", Line: 1, Reason: "prices are \"small\""})
	if err != nil || again.Scope().Digest == scope.Digest ||
		!bytes.Contains(again.prompt, []byte(`"dismissed":[{"title":"Overflow","path":"a.go","line":1,"reason":"prices are \"small\""}]`)) {
		t.Fatal("the model has to hear what was dismissed, and why", err)
	}
	changes, err := reviewed(input)
	if err != nil ||
		len(changes) != 3 || changes[0].Before != "base\n" || changes[0].After != "edited\nline two" || changes[0].AfterMode != "100755" ||
		changes[1].BeforeMode != "000000" || changes[2].AfterMode != "000000" || input.Scope().Files[0] != "a.go" {
		t.Fatalf("review contents: %+v, %v", changes, err)
	}
	if got := git(t, dir, "status", "--porcelain"); got != "M a.go" {
		t.Fatal("review touched checkout", got)
	}
	if _, err := PrepareReview(t.Context(), dir, "o/other", base, head); err == nil {
		t.Fatal("reviewed another repository")
	}
}

func reviewed(in ReviewInput) ([]reviewFile, error) {
	var got struct {
		Files    []reviewFile `json:"files"`
		NotShown []NotShown   `json:"not_shown"`
	}
	err := json.Unmarshal(bytes.TrimPrefix(in.prompt, []byte(reviewInstructions)), &got)
	if err == nil && !reflect.DeepEqual(got.NotShown, in.scope.NotShown) {
		err = errors.New("the model was not told about all missing files")
	}
	return got.Files, err
}

func TestReviewShowsEveryKindOfText(t *testing.T) {
	s := newStackFixture(t)
	module := func(id string) string { return "160000 commit " + strings.Repeat(id, 40) + "\tmodule\x00" }
	base := s.commit(s.file("100644", "run.sh", "true\n") + s.file("120000", "link", "old") + module("a") + s.file("100644", "gone.sql", "drop\n"))
	dir := func(name, inner string) string {
		return "040000 tree " + s.git(inner, "mktree", "-z") + "\t" + name + "\x00"
	}
	head := s.commit(s.file("100755", "run.sh", "true\n")+s.file("120000", "link", "new")+module("b")+
		s.file("100644", "README.md", "# <Docs> & more\n")+dir(".github", s.file("100644", "ci.yml", "on: push\n"))+
		s.file("100644", ".env.local", "TOKEN=hidden")+s.file("100644", "logo.png", "\x89PNG\x00hidden")+
		s.file("100644", "Cargo.lock", "hidden")+s.file("100644", "latin.txt", "hidden \xe6"), base)
	in, err := PrepareReview(t.Context(), s.dir, "", base, head)
	if err != nil {
		t.Fatal(err)
	}
	if want := []NotShown{{".env.local", "name suggests that it holds secrets", true}, {"latin.txt", "text is not UTF-8", true},
		{"Cargo.lock", "generated lockfile", false}, {"logo.png", "binary", false}}; !slices.Equal(in.scope.NotShown, want) {
		t.Fatalf("not shown: %+v", in.scope.NotShown)
	}
	files, err := reviewed(in)
	if err != nil || strings.Contains(string(in.prompt), "hidden") || !strings.Contains(string(in.prompt), "# <Docs> & more") {
		t.Fatalf("%v\n%s", err, in.prompt)
	}
	var got []string
	for _, f := range files {
		got = append(got, fmt.Sprintf("%d %s %s-%s %q %q %q", f.ID, f.Path, f.BeforeMode, f.AfterMode, f.Before, f.After, f.Diff))
	}
	if want := []string{
		`1 .github/ci.yml 000000-100644 "" "on: push\n" ""`, `2 README.md 000000-100644 "" "# <Docs> & more\n" ""`, `3 gone.sql 100644-000000 "drop\n" "" ""`,
		`4 link 120000-120000 "old" "new" ""`, `5 module 160000-160000 "Subproject commit ` + strings.Repeat("a", 40) + `\n" "Subproject commit ` + strings.Repeat("b", 40) + `\n" ""`,
		`6 run.sh 100644-100755 "true\n" "true\n" ""`,
	}; !slices.Equal(got, want) {
		t.Fatalf("got\n%s", strings.Join(got, "\n"))
	}
}

func TestReviewTurnsTheLargestFilesIntoDiffsFirst(t *testing.T) {
	s := newStackFixture(t)
	lines := func(n int, edit map[int]string) string {
		var b strings.Builder
		for i := 1; i <= n; i++ {
			if text, ok := edit[i]; ok {
				b.WriteString(text)
			} else {
				fmt.Fprintf(&b, "line %d of a long file with some more words in it\n", i)
			}
		}
		return b.String()
	}
	small, change := lines(200, nil), map[int]string{3000: "", 5000: "added one\nline 5000 changed\n"}
	base := s.commit(s.file("100644", "big.go", lines(8000, nil)) + s.file("100644", "small.go", small) + s.file("100644", "data.sql", "x\n") + s.file("100644", "vast.json", lines(120_000, nil)))
	head := s.commit(s.file("100644", "big.go", lines(8000, change))+s.file("100644", "small.go", small+"end\n")+
		s.file("100644", "data.sql", strings.Repeat("insert into t values (1);\n", MaxReviewInput/20))+s.file("100644", "vast.json", lines(120_000, map[int]string{70_000: "one edit\n"})), base)
	in, err := PrepareReview(t.Context(), s.dir, "", base, head)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(in.scope.Files, []string{"big.go", "small.go", "vast.json"}) || !slices.Equal(in.scope.AsDiff, []string{"big.go", "vast.json"}) ||
		!slices.Equal(in.scope.NotShown, []NotShown{{"data.sql", "too large", true}}) || len(in.prompt) > MaxReviewInput {
		t.Fatalf("scope %+v, %d bytes", in.scope, len(in.prompt))
	}
	files, err := reviewed(in)
	if err != nil || files[1].Before != small || files[1].After != small+"end\n" {
		t.Fatal("a file that fits was not sent whole", err)
	}
	if want := [][]span{{{2960, 3039}, {4959, 5040}}, {{1, 201}}, {{69_960, 70_040}}}; !reflect.DeepEqual(in.seen, want) {
		t.Fatalf("the model saw %v", in.seen)
	}
	for _, want := range []string{
		"...\n2960 line 2960 of", "2999  line 2999 of", "\n  -line 3000 of", "\n3000  line 3001 of", "...\n4959  line 4960 of",
		"\n  -line 5000 of", "\n4999 +added one\n5000 +line 5000 changed\n5001  line 5001 of",
	} {
		if want == "...\n2960 line 2960 of" {
			want = "...\n2960  line 2960 of"
		}
		if !strings.Contains(files[0].Diff, want) {
			t.Errorf("missing %q", want)
		}
	}
	after := strings.Split(lines(8000, change), "\n")
	for text := range strings.Lines(files[0].Diff) { // every number points at that very line
		if n, content, ok := strings.Cut(text, " "); ok && n != "" {
			if i, err := strconv.Atoi(n); err != nil || after[i-1] != strings.TrimSuffix(content[1:], "\n") {
				t.Fatalf("wrong number in %q", text)
			}
		}
	}
}

func TestReviewTightensDiffsBeforeItLeavesAnyOut(t *testing.T) {
	s := newStackFixture(t)
	var before, after string
	for i := range 14 { // each file has a change every 100 lines
		var a, b strings.Builder
		for n := range 1500 {
			fmt.Fprintf(&a, "line %d with enough words to make it as long as code\n", n)
			if n%100 == 0 {
				b.WriteString("changed\n")
			} else {
				fmt.Fprintf(&b, "line %d with enough words to make it as long as code\n", n)
			}
		}
		name := fmt.Sprintf("f%02d.go", i)
		before, after = before+s.file("100644", name, a.String()), after+s.file("100644", name, b.String())
	}
	base := s.commit(before)
	in, err := PrepareReview(t.Context(), s.dir, "", base, s.commit(after, base))
	if err != nil {
		t.Fatal(err)
	}
	wide, tight := 0, 0
	for _, lines := range in.seen {
		if slices.Contains(lines, span{91, 111}) {
			tight++
		} else {
			wide++
		}
	}
	if len(in.scope.Files) != 14 || len(in.scope.NotShown) != 0 || wide == 0 || tight == 0 || len(in.prompt) > MaxReviewInput || len(in.prompt) < MaxReviewInput*4/5 {
		t.Fatalf("%d files, %d wide and %d tight, %d left out, %d bytes", len(in.scope.Files), wide, tight, len(in.scope.NotShown), len(in.prompt))
	}
}

func TestReviewNoticesTextThatTurnsIntoSomethingElse(t *testing.T) {
	s := newStackFixture(t)
	huge, long := strings.Repeat("\x00binary", maxReviewRead/6), strings.Repeat("a line of text\n", maxReviewRead/12)
	row := func(name, before, after string) [3]string { return [3]string{name, before, after} }
	var before, after string
	for _, f := range [][3]string{
		row("1-replaced.txt", "text\n", "\x00"), row("2-restored.txt", "\x00", "text\n"), row("3-image.png", "\x00a", "\x00b"),
		row("4-placeholder.png", "", "\x00"), row("5-huge.bin", "small\x00", huge), row("6-was-text.bin", "text\n", huge),
		row("7-cut.txt", long+"end\n", long+"\x00\n"), row("7-utf16.rc", "\xff\xfea\x00", "\xff\xfeb\x00"), row("8-ok.go", "a\n", "b\n"),
	} {
		before, after = before+s.file("100644", f[0], f[1]), after+s.file("100644", f[0], f[2])
	}
	base := s.commit(before + s.file("100644", "9-mode.bin", "\x00") + s.file("100644", "gone.bin", huge))
	in, err := PrepareReview(t.Context(), s.dir, "", base, s.commit(after+s.file("100755", "9-mode.bin", "\x00")+s.file("100644", "new.bin", huge), base))
	if err != nil {
		t.Fatal(err)
	}
	const mixed = "changed between text and binary"
	if want := []NotShown{{"1-replaced.txt", mixed, true}, {"2-restored.txt", mixed, true}, {"6-was-text.bin", mixed, true}, {"7-cut.txt", mixed, true}, {"7-utf16.rc", "text is not UTF-8", true},
		{"3-image.png", "binary", false}, {"4-placeholder.png", "binary", false}, {"5-huge.bin", "binary", false}, {"gone.bin", "binary", false}, {"new.bin", "binary", false},
	}; !slices.Equal(in.scope.NotShown, want) {
		t.Fatalf("not shown: %+v", in.scope.NotShown)
	}
	if files, err := reviewed(in); err != nil || len(files) != 2 || files[1].Path != "9-mode.bin" || files[1].Diff != "Only the mode changed.\n" {
		t.Fatalf("%+v %v", files, err)
	}
}

func TestReviewUsesAllTheRoomItHas(t *testing.T) {
	s := newStackFixture(t)
	g := objectGit{dir: s.dir, maxOutput: maxReviewRead}
	dismissed := []v3.Dismissal{{Title: "Overflow", Reason: "prices are small"}}
	for extra, want := range map[int]int{-3: 0, 1: 1} { // the estimate may be three bytes too high, never too low
		f := reviewFile{ID: 1, Path: "a.txt", BeforeMode: "000000", AfterMode: "100644", ids: [2]string{noBlob, noBlob}}
		f.After = strings.Repeat("x", maxReviewData-len(encode(reviewData{[]reviewFile{f}, nil, dismissed}))-len(`,"after":""`)+extra)
		f.size = len(encode(f))
		files, missing, err := g.fit(t.Context(), []reviewFile{f}, nil, dismissed)
		if n := len(encode(reviewData{files, missing, dismissed})); err != nil || len(missing) != want || want == 0 && n != maxReviewData-3 {
			t.Fatalf("%d left out, %d of %d bytes, %v", len(missing), n, maxReviewData, err)
		}
	}
}

func TestReviewNarrowsADiffThatIsTooLargeToRead(t *testing.T) {
	s := newStackFixture(t)
	// 40 lines around each change are more than Git may return, 10 are not.
	var a, b strings.Builder
	for i := range 2000 {
		line := strings.Repeat("x", 110) + "\n"
		a.WriteString(line)
		if i%100 == 50 {
			line = "changed\n"
		}
		b.WriteString(line)
	}
	base := s.commit(s.file("100644", "a.txt", a.String()))
	head := s.commit(s.file("100755", "a.txt", b.String()), base)
	ids := [2]string{s.git("", "rev-parse", base+":a.txt"), s.git("", "rev-parse", head+":a.txt")}
	g := objectGit{dir: s.dir, maxOutput: 100 << 10}
	f := reviewFile{Path: "a.txt", BeforeMode: "100644", AfterMode: "100755", ids: ids}
	if reason, _, err := g.readText(t.Context(), &f); err != nil || reason != "" || len(f.seen) != 20 || f.seen[0] != (span{41, 61}) {
		t.Fatalf("%q %v %v", reason, f.seen, err)
	}
	f = reviewFile{Path: "a.txt", BeforeMode: "100644", AfterMode: "100755", ids: [2]string{ids[0], ids[0]}}
	if reason, _, err := g.readText(t.Context(), &f); err != nil || reason != "" || f.Diff != "Only the mode changed.\n" || f.seen != nil {
		t.Fatalf("mode change of a large file: %q %+v %v", reason, f, err)
	}
	g.maxOutput = 20 << 10
	f = reviewFile{Path: "a.txt", BeforeMode: "100644", AfterMode: "100755", ids: ids}
	if reason, blocks, err := g.readText(t.Context(), &f); err != nil || reason != tooLarge || !blocks {
		t.Fatalf("%q %t %v", reason, blocks, err)
	}
}

func TestReviewNeedsSomethingToShow(t *testing.T) {
	s := newStackFixture(t)
	base := s.commit("")
	lock := s.commit(s.file("100644", "go.sum", "x"), base)
	if _, err := PrepareReview(t.Context(), s.dir, "", base, lock); err == nil || !strings.Contains(err.Error(), "go.sum (generated lockfile)") {
		t.Fatalf("reviewed nothing: %v", err)
	}
	// Nothing generates a lockfile that is a symlink.
	in, err := PrepareReview(t.Context(), s.dir, "", lock, s.commit(s.file("120000", "go.sum", "../elsewhere"), lock))
	if files, _ := reviewed(in); err != nil || len(files) != 1 || files[0].After != "../elsewhere" {
		t.Fatalf("%+v, %v", files, err)
	}
	head := s.commit(s.file("100644", "main.go", "data"), base)
	for _, invalid := range []string{head[:7], base, "HEAD", s.git("", "rev-parse", head+"^{tree}"), s.commit("", base)} {
		if _, err := PrepareReview(t.Context(), s.dir, "", base, invalid); err == nil {
			t.Fatal("accepted invalid or empty comparison", invalid)
		}
	}
}

func TestNamesThatSuggestSecrets(t *testing.T) {
	for name, want := range map[string]bool{
		".env": true, "app/.env.production": true, ".envrc": true, ".env-prod": true, ".docker/config.json": true, "home/.kube/config": true, "auth.json": true, "infra/terraform.tfstate": true, "terraform.tfstate.backup": true, "prod.auto.tfvars": true, "prod.env": true, "certs/site.pem": true, "id_ed25519": true, ".npmrc": true, "secrets.yaml": true,
		"config/secrets/db.json": true, "aws-credentials": true, "KEYS/APP.KEY": true,
		".env.example": false, ".envrc.sample": false, "id_rsa.pub": false, ".github/workflows/ci.yml": false, "application_credentials.py": false, "docs/secrets.md": false, "docs/credentials.markdown": false, "scripts/check-credentials.sh": false,
		"internal/secret/store.go": false, "keyboard.json": false, "src/config.json": false, ".git/config": false, "docker/config.json": false, "environment.toml": false,
	} {
		if got := mayHoldSecrets(name); got != want {
			t.Errorf("%s: %t", name, got)
		}
	}
	// The fixer edits files, so its rules stay narrower.
	for _, name := range []string{"README.md", ".github/ci.go", "application_credentials.py", "ci.yml"} {
		if sourcePath(name) {
			t.Errorf("the fixer may now edit %s", name)
		}
	}
}
