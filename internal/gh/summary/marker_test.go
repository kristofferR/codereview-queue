package summary

import (
	"strings"
	"testing"
)

func TestSummaryEnvelope(t *testing.T) {
	for _, model := range []string{"", "Example Model"} {
		note, err := Note(model, "")
		if err != nil {
			t.Fatal(err)
		}
		body := Stamp("o/r#1", note, "text\n")
		if got, payload, ok := Parse("o/r#1", body); !ok || got != note || payload != "text" {
			t.Fatalf("invalid envelope for %q", model)
		}
		if _, _, ok := Parse("o/r#2", body); ok {
			t.Fatal("summary replayed on another PR")
		}
		for _, changed := range []string{body + "!", Stamp("o/r#1", "arbitrary\n", "text"), body + Marker, strings.Replace(body, "Example", "Other", 1)} {
			if _, _, ok := Parse("o/r#1", changed); changed != body && ok {
				t.Fatal("edited summary accepted")
			}
		}
	}
}

func TestPreservesArchive(t *testing.T) {
	one := "<pre><code>" + Archived("one\n</code></pre> @user") + "</code></pre>"
	two := "<pre><code>two</code></pre>"
	old := strings.Join([]string{one, two, one}, "\n")
	reordered := "<details>\n<summary>reviews</summary>\n\n" + strings.Join([]string{two, one, one, two}, "\n\n") + "\n</details>"
	if !PreservesArchive(old, reordered) || !HasArchive(reordered, "one\n</code></pre> @user") {
		t.Fatal("reordering lost the archive")
	}
	for _, next := range []string{one + "\n" + two, "plain text", old + "\n<pre><code>", one + two + "<pre><code>" + one} {
		if PreservesArchive(old, next) {
			t.Fatalf("accepted incomplete archive %q", next)
		}
	}
}
