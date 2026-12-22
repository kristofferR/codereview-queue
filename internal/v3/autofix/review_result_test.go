package autofix

import (
	"fmt"
	"strings"
	"testing"
)

func TestLocalReviewBindsEveryResultToItsInput(t *testing.T) {
	in := ReviewInput{scope: ReviewScope{Head: strings.Repeat("a", 40), Files: []string{"a.go", "gone.go"}}, seen: [][]span{{{1, 8}}, nil}}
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

func TestReviewIsCleanOnlyForWhatItSaw(t *testing.T) {
	const clean = `{"result":"clean","reviewed":[1],"findings":[]}`
	at := func(line string) []byte {
		return []byte(`{"result":"findings","reviewed":[1],"findings":[{"file":1,"line":` + line + `,"title":"Wrong bound","detail":"One too many."}]}`)
	}
	in := ReviewInput{scope: ReviewScope{Head: strings.Repeat("a", 40), Files: []string{"a.go"}}, seen: [][]span{{{10, 20}, {50, 60}}}}
	for line, want := range map[string]bool{"0": false, "9": false, "10": true, "20": true, "21": false, "49": false, "60": true, "61": false} {
		if _, err := in.result("local", at(line)); (err == nil) != want {
			t.Errorf("a finding on line %s: %v", line, err)
		}
	}
	in.scope.NotShown = []NotShown{{"logo.png", "binary", false}, {"bun.lock", "generated lockfile", false}}
	got, err := in.result("local", []byte(clean))
	if err != nil || got.Result != "clean" || !strings.Contains(got.Body, "not shown to the model: logo.png (binary), bun.lock (generated lockfile)") {
		t.Fatalf("%+v, %v", got, err)
	}
	in.scope.NotShown = append(in.scope.NotShown, NotShown{"data.sql", "too large", true})
	if got, err = in.result("local", []byte(clean)); err != nil || got.Result != "unavailable" || !strings.Contains(got.Body, "data.sql (too large)") {
		t.Fatalf("called an incomplete review clean: %+v, %v", got, err)
	}
	for i := range 200 {
		in.scope.NotShown = append(in.scope.NotShown, NotShown{fmt.Sprintf("%d.png", i), "binary", false})
	}
	if got, err = in.result("local", at("15")); !strings.Contains(got.Body, "199.png (binary)") || err != nil || got.Result != "findings" || len(got.Findings) != 1 || !strings.Contains(got.Body, "data.sql") {
		t.Fatalf("lost a finding of an incomplete review: %+v, %v", got, err)
	}
}
