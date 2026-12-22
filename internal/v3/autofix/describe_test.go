package autofix

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestDescriptionIsOneCompleteAnswer(t *testing.T) {
	const good = `{"result":"described","before":"It crashed.","after":"It waits.","points":["One more thing."]}`
	text, err := described([]byte(good))
	if err != nil || text.Before != "It crashed." || text.After != "It waits." || !slices.Equal(text.Points, []string{"One more thing."}) || text.Model != "" {
		t.Fatalf("%+v, %v", text, err)
	}
	for _, bad := range []string{
		strings.Replace(good, `"result":"described",`, "", 1), strings.Replace(good, "described", "unavailable", 1), strings.Replace(good, "described", "clean", 1),
		strings.Replace(good, `"It waits."`, `null`, 1), strings.Replace(good, `"One more thing."`, `7`, 1),
		strings.Replace(good, `"after"`, `"model":"Someone Else","after"`, 1), strings.Replace(good, `"after"`, `"before":"x","after"`, 1), "It waits.",
	} {
		if _, err := described([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	for name, want := range map[string]string{"gpt-6-astra": "GPT-6-Astra", "gpt-6.2-sol": "GPT-6.2-Sol", "o9": "O9"} {
		if got := (Model{Name: name}).DisplayName(); got != want {
			t.Errorf("%s is shown as %s, want %s", name, got, want)
		}
	}
}

func TestDescriptionSaysWhatItDidNotSee(t *testing.T) {
	s := newStackFixture(t)
	lines := strings.Repeat("same\n", 30)
	base := s.commit(s.file("100644", "main.go", lines+"old\n"+lines) + s.file("100644", "gone.go", "retired\n"))
	tree := s.file("100644", "main.go", lines+"new\n"+lines) + s.file("100644", "README.md", "docs\n") +
		s.file("100644", ".github.yml", "hidden\n") + s.file("100644", "client_secret.json", "hidden\n") + s.file("100644", "logo.go", strings.Repeat("a\n", 5_000)+"\x00") + // past what Git looks at

		s.file("100644", "big_test.go", strings.Repeat("a\n", maxPatches/3))
	in, err := PrepareDescription(t.Context(), s.dir, "", base, s.commit(tree, base))
	if err != nil {
		t.Fatal(err)
	}
	scope, prompt := in.Scope(), string(in.prompt)
	if !slices.Equal(scope.Files, []string{"README.md", "gone.go", "main.go"}) ||
		!slices.Equal(scope.NotShown, []string{".github.yml", "big_test.go", "client_secret.json", "logo.go"}) || scope.Digest == "" {
		t.Fatalf("wrong scope %+v", scope)
	}
	if !strings.HasPrefix(prompt, describeInstructions) || !strings.Contains(prompt, `-old\n+new\n`) || !strings.Contains(prompt, "-retired") ||
		strings.Contains(prompt, "hidden") || strings.Count(prompt, `\n same`) != 16 {
		t.Fatalf("wrong input:\n%s", prompt[len(describeInstructions):])
	}
	var many strings.Builder
	for i := range maxDescribed + 5 {
		many.WriteString(s.file("100644", fmt.Sprintf("f%03d.go", i), "x\n"))
	}
	if in, err = PrepareDescription(t.Context(), s.dir, "", base, s.commit(many.String(), base)); err != nil || len(in.scope.Files) != maxDescribed || len(in.scope.NotShown) != 7 {
		t.Fatalf("%d shown, %d not, %v", len(in.scope.Files), len(in.scope.NotShown), err)
	}
	if _, err := PrepareDescription(t.Context(), s.dir, "", base, s.commit(s.file("100644", "main.go", lines+"old\n"+lines)+s.file("100644", "gone.go", "retired\n")+s.file("100644", ".env", "x"), base)); err == nil {
		t.Fatal("described a change it cannot see at all")
	}
}

func TestDescriptionReadsOnlyTheFilesItChecked(t *testing.T) {
	s := newStackFixture(t)
	base := s.commit(s.file("100644", "conf.json", "{}\n") + s.file("100644", "run.sh", "true\n") + s.file("100644", "main.go", "old\n"))
	dir := s.git("100644 blob "+s.git("hidden\n", "hash-object", "-w", "--stdin")+"\t.env\n", "mktree")
	// One file became a directory, one only changed its mode, one is empty.
	tree := "040000 tree " + dir + "\tconf.json\x00" + s.file("100755", "run.sh", "true\n") + s.file("100644", "main.go", "new\n") + s.file("100644", "empty.go", "")
	// A large source file must not keep the test after it out.
	tree += s.file("100644", "huge.go", strings.Repeat("a\n", maxPatches/2)) + s.file("100644", "main_test.go", "test\n")
	for i := range 5 * maxDescribed {
		tree += s.file("100644", fmt.Sprintf(".hidden%d", i), "hidden\n")
	}
	in, err := PrepareDescription(t.Context(), s.dir, "", base, s.commit(tree, base))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(in.scope.Files, []string{"empty.go", "main.go", "main_test.go", "run.sh"}) || len(in.scope.NotShown) != 5*maxDescribed+3 {
		t.Fatalf("shown %q, %d not", in.scope.Files, len(in.scope.NotShown))
	}
	if prompt := string(in.prompt); strings.Contains(prompt, "+hidden") || !strings.Contains(prompt, "new mode 100755") {
		t.Fatal("sent a hidden file, or lost the mode change")
	}
}
