package state

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestV2PendingWriteSurvivesNormalizationAndRewrite(t *testing.T) {
	var st State
	err := json.Unmarshal([]byte(`{"v2_pending_writes":{"receipt":{
		"action":"primary","repo":"o/pilot","pr":4,"writer":"old process",
		"at":"2026-11-01T12:00:00Z","future_receipt":{"part":2}
	}}}`), &st)
	if err != nil {
		t.Fatal(err)
	}
	if st.RetireMerged("o/pilot", 5) || !st.RetireMerged("o/pilot", 4) || st.RetireMerged("o/pilot", 4) {
		t.Fatal("retirement must record a merge exactly once on the matching receipt")
	}
	st.Normalize(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	st = Clone(st)
	if w := st.V2PendingWrites["receipt"]; !w.Metered() || w.PR != 4 || !w.Merged {
		t.Fatalf("old pending write was lost: %+v", w)
	}
	out, err := json.Marshal(st)
	if err != nil || !strings.Contains(string(out), `"future_receipt":{"part":2}`) {
		t.Fatalf("rewrite dropped unknown receipt details: %s %v", out, err)
	}
}
