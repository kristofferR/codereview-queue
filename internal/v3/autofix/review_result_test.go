package autofix

import (
	"strings"
	"testing"
)

func TestLocalReviewBindsEveryResultToItsInput(t *testing.T) {
	in := ReviewInput{scope: ReviewScope{Head: strings.Repeat("a", 40), Files: []string{"a.go", "gone.go"}}, lines: []int{8, 0}}
	const finding = `{"file":1,"line":8,"title":"Wrong bound","detail":"At the boundary this includes an extra item."}`
	const findings = `{"result":"findings","reviewed":[1,2],"findings":[` + finding + `]}`
	const clean = `{"result":"clean","reviewed":[1,2],"findings":[]}`
	got, err := in.result("local", []byte(findings))
	if err != nil || got.Result != "findings" || len(got.Findings) != 1 || !strings.Contains(got.Body, "extra item") {
		t.Fatal(got, err)
	}
	f := got.Findings[0]
	if f.Head != in.scope.Head || f.ID == "" || f.Path != "a.go" || f.Line != 8 {
		t.Fatal(f)
	}
	other, _ := in.result("second", []byte(findings))
	if other.Findings[0].ID == f.ID {
		t.Fatal("different reviewers shared one finding")
	}
	for _, valid := range []string{clean, `{"result":"unavailable","reviewed":[],"findings":[]}`, strings.Replace(findings, `"file":1,"line":8`, `"file":2,"line":0`, 1)} {
		if _, err := in.result("local", []byte(valid)); err != nil {
			t.Errorf("expected valid result: %v", err)
		}
	}
	for _, bad := range []string{
		strings.Replace(clean, "1,2", "1", 1), strings.Replace(clean, "1,2", "1,1", 1),
		strings.Replace(clean, "1,2", "1,3", 1), strings.Replace(clean, "clean", "findings", 1),
		strings.Replace(clean, `"result"`, `"result":"unavailable","result"`, 1),
		strings.Replace(clean, `"reviewed"`, `"receipt":123,"reviewed"`, 1),
		strings.Replace(clean, `"findings":[]`, `"findings":null`, 1),
		strings.Replace(findings, "findings", "clean", 1), strings.Replace(findings, "8", "9", 1),
		strings.Replace(findings, "8", "0", 1), strings.Replace(findings, `"file":1`, `"file":2`, 1),
		strings.Replace(findings, `"line":8`, `"line":999,"line":8`, 1),
		strings.Replace(findings, `"file":1`, `"path":"other.go","file":1`, 1),
		strings.Replace(findings, finding, finding+","+finding, 1),
	} {
		if _, err := in.result("local", []byte(bad)); err == nil {
			t.Errorf("accepted invalid result %s", bad)
		}
	}
}
