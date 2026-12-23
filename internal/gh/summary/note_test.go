package summary

import (
	"strings"
	"testing"
)

func TestNoteNamesAPersonOnlyWhenAsked(t *testing.T) {
	const wrote = "> [!NOTE]\n> 🤖 **GPT-6.2 Luna wrote the description of this change**\n\n"
	if note, err := Note("GPT-6.2 Luna", ""); err != nil || note != wrote {
		t.Fatalf("%q, %v", note, err)
	}
	for _, name := range []string{"Alex", "Åse O'Neil-Berg", "Siobhán O’Neill", "Jose\u0301", "李雷"} {
		if note, err := Note("GPT-6.2 Luna", name); err != nil || !strings.Contains(note, "**GPT-6.2 Luna responding on behalf of "+name+"**") {
			t.Errorf("%q, %v", note, err)
		}
	}
	for _, name := range []string{"@alex", "a**b", "a\nb", "[x](y)", " alex"} {
		if _, err := Note("GPT-6.2 Luna", name); err == nil {
			t.Errorf("%q was taken", name)
		}
	}
}

func TestReportStaysOursUnderAnotherName(t *testing.T) {
	for _, name := range []string{"", "Alex", "Åse", "Siobhán O’Neill"} {
		note, _ := Note("GPT-6.2 Luna", name)
		body := Stamp("o/r#1", note, "text")
		if _, payload, ok := Parse("o/r#1", body); !ok || payload != "text" {
			t.Errorf("not recognized: %q", body)
		}
		if name == "Alex" {
			if _, _, ok := Parse("o/r#1", strings.Replace(body, "Alex", "**bold** Alex", 1)); ok {
				t.Error("another note was taken")
			}
		}
	}
}
