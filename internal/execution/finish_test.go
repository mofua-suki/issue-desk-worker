package execution

import (
	"encoding/json"
	"strings"
	"testing"

	"issue-desk-worker/internal/journal"
)

// passedTestOn returns a complete passing fixed test observed on sha, with
// every field intake requires of the cause observation and the diagnostic.
func passedTestOn(sha string) json.RawMessage {
	return encode(TestResult{
		Passed:     true,
		Diagnostic: &TestDiagnostic{Version: 1, Source: "fixed-test", Head: sha, Reason: "passed"},
		Observation: map[string]any{
			"sha": sha, "baseSha": strings.Repeat("c", 40), "at": "2026-12-03T00:00:00Z", "source": "fixed-test",
			"command": strings.Repeat("d", 64), "environment": strings.Repeat("e", 64), "conditionsComplete": true,
			"complete": true, "passed": true, "failures": []any{}, "environmentFailure": nil,
		},
	})
}

// TestRecordStateBindsControllerTestToReportedHead checks that a passing test
// from an earlier head is not attached to a state for another head, so intake
// does not reject the whole report with 409 execution_test_invalid.
func TestRecordStateBindsControllerTestToReportedHead(t *testing.T) {
	headA, headB := strings.Repeat("a", 40), strings.Repeat("b", 40)
	record := func(tested, head string) *journal.Record {
		return &journal.Record{ID: 7, ExecutionPlanSHA: "plan", Head: head, Branch: "work", Test: passedTestOn(tested)}
	}
	cases := []struct {
		name           string
		tested, head   string
		status         string
		view           map[string]any
		wantController bool
	}{
		{"running on the tested head", headA, headA, "running", map[string]any{}, true},
		{"running after the head moved", headA, headB, "running", map[string]any{}, false},
		{"held after the head moved", headA, headB, "held", map[string]any{}, false},
		{"held on the tested head", headA, headA, "held", map[string]any{}, true},
		{"merged keeps the merge binding", headA, headB, "merged", map[string]any{}, true},
		{"held with merged code keeps the merge binding", headA, headB, "held", map[string]any{"codeMerged": true}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state := recordState(record(c.tested, c.head), c.status, "", c.head, c.view, nil)
			if got := hasJSON(state.ControllerTest); got != c.wantController {
				t.Fatalf("ControllerTest attached=%v, want %v", got, c.wantController)
			}
			if c.wantController {
				var sent struct {
					PlanSHA string          `json:"planSHA"`
					Test    json.RawMessage `json:"test"`
				}
				if json.Unmarshal(state.ControllerTest, &sent) != nil || sent.PlanSHA != "plan" || string(sent.Test) != string(passedTestOn(c.tested)) {
					t.Fatalf("ControllerTest=%s", state.ControllerTest)
				}
			}
		})
	}

	// The head checked is the one the state reports, not the record's.
	if state := recordState(record(headA, headA), "running", "", headB, map[string]any{}, nil); hasJSON(state.ControllerTest) {
		t.Fatalf("a test on the record head was attached to a state reporting another head")
	}
	// Both fields intake reads must name the head; either missing or different drops the proof.
	for name, test := range map[string]TestResult{
		"no observed sha":      {Passed: true, Diagnostic: &TestDiagnostic{Head: headA, Reason: "passed"}, Observation: map[string]any{"passed": true}},
		"no diagnostic":        {Passed: true, Observation: map[string]any{"sha": headA}},
		"diagnostic elsewhere": {Passed: true, Diagnostic: &TestDiagnostic{Head: headB, Reason: "passed"}, Observation: map[string]any{"sha": headA}},
	} {
		r := record(headA, headA)
		r.Test = encode(test)
		if state := recordState(r, "running", "", headA, map[string]any{}, nil); hasJSON(state.ControllerTest) {
			t.Fatalf("%s: ControllerTest attached", name)
		}
	}
	// An empty reported head never matches.
	if state := recordState(record("", ""), "running", "", "", map[string]any{}, nil); hasJSON(state.ControllerTest) {
		t.Fatalf("a test without a head was attached")
	}
}
