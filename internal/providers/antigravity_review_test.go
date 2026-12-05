package providers

import (
	"encoding/json"
	"strings"
	"testing"

	"issue-desk-worker/internal/process"
)

const agyFixtureAnswer = `{"decision":"approve","summary":"isolated fixture","breaking":false,"tooLarge":false,"findings":[],"findingKinds":[],"findingSeverities":[],"findingSpecs":[],"followups":[],"improvements":[],"postMergeChecks":[],"userJudgments":[],"resolvableUncertainties":[]}`

func TestAntigravityReviewAcceptsOnlyCleanStructuredResult(t *testing.T) {
	const answer = agyFixtureAnswer
	const cleanResult = `{"event":"result","result":{"status":"SUCCESS","response":"synthetic review","structured_output":` + answer + `}}`
	rawResponse, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	responseOnly := `{"event":"result","result":{"status":"SUCCESS","response":` + string(rawResponse) + `}}`
	responseWith := func(text string) string {
		t.Helper()
		raw, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		return `{"event":"result","result":{"status":"SUCCESS","response":` + string(raw) + `}}`
	}
	const cleanSteps = `{"event":"init"}` + "\n" +
		`{"event":"step_update","step_update":{"step_type":"user_input"}}` + "\n" +
		`{"event":"step_update","step_update":{"step_type":"agent_response","tool_info":null,"subagent_info":null}}` + "\n" +
		`{"event":"step_update","step_update":{"step_type":"finish"}}` + "\n"
	for _, tc := range []struct {
		name, out, stderr string
		accept            bool
	}{
		{name: "clean with terminal message", out: "Starting Antigravity\n" + cleanSteps + cleanResult, accept: true},
		{name: "custom agent returns JSON in its response", out: cleanSteps + responseOnly, accept: true},
		{name: "CLI repeats the same completed review", out: cleanSteps + responseWith(answer+"\n"+answer+"\n"+answer), accept: true},
		{name: "CLI returns two different reviews", out: responseWith(answer + "\n" + strings.Replace(answer, "approve", "hold", 1))},
		{name: "CLI adds an incomplete object after a review", out: responseWith(answer + "\n" + "{")},
		{name: "custom agent response violates schema", out: strings.Replace(responseOnly, `approve`, `unknown`, 1)},
		{name: "tool event before JSON response", out: `{"event":"step_update","step_update":{"step_type":"tool"}}` + "\n" + responseOnly},
		{name: "unknown event after result", out: cleanResult + "\n" + `{"event":"unexpected"}`},
		{name: "unknown step after result", out: cleanResult + "\n" + `{"event":"step_update","step_update":{"step_type":"unexpected"}}`},
		{name: "non-event JSON after result", out: cleanResult + "\n" + `[]`},
		{name: "failure status", out: strings.Replace(cleanResult, "SUCCESS", "ERROR", 1)},
		{name: "empty response", out: strings.Replace(cleanResult, `"response":"synthetic review"`, `"response":" "`, 1)},
		{name: "tool payload in allowed step", out: cleanResult + "\n" + `{"event":"step_update","step_update":{"step_type":"agent_response","tool_info":{"name":"read_file"}}}`},
		{name: "subagent after result", out: cleanResult + "\n" + `{"event":"step_update","step_update":{"step_type":"subagent"}}`},
		{name: "denied action", out: strings.Replace(cleanResult, `"status":`, `"denied_actions":["synthetic deny"],"status":`, 1)},
		{name: "tool warning", out: cleanResult, stderr: "Warning: synthetic tool diagnostic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Request{Review: true, Settings: Settings{Provider: "antigravity"}}
			got, err := agyReviewAnswer(r, process.Result{Started: true, Out: tc.out, Err: tc.stderr}, nil)
			if tc.accept {
				if err != nil || got.Outcome != "completed" || string(got.JSON) != answer {
					t.Fatalf("synthetic response rejected: %v", err)
				}
			} else if err == nil || got.Outcome != "failed" || len(got.JSON) != 0 {
				t.Fatal("invalid synthetic response was accepted")
			}
		})
	}
}

func TestAntigravityCallsReview(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		want        *int64
	}{
		{"positive", `,"num_turns":7`, int64Ptr(7)}, {"zero", `,"num_turns":0`, int64Ptr(0)},
		{"missing", "", nil}, {"null", `,"num_turns":null`, nil}, {"negative", `,"num_turns":-1`, nil},
		{"fraction", `,"num_turns":1.5`, nil}, {"string", `,"num_turns":"1"`, nil}, {"overflow", `,"num_turns":9223372036854775808`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := `{"event":"result","result":{"status":"SUCCESS","response":"review","structured_output":` + agyFixtureAnswer + tc.field + `}}`
			for _, code := range []int{0, 1} {
				a, err := agyReviewAnswer(Request{Review: true, Settings: Settings{Provider: "antigravity"}}, process.Result{Started: true, Out: out, Code: code}, nil)
				if (err != nil) != (code != 0) {
					t.Fatalf("code=%d: %v", code, err)
				}
				if (a.Usage.Calls == nil) != (tc.want == nil) || (tc.want != nil && *a.Usage.Calls != *tc.want) {
					t.Fatalf("code=%d calls=%v want=%v", code, a.Usage.Calls, tc.want)
				}
			}
		})
	}
	for _, out := range []string{
		`{"event":"step_update","num_turns":8,"step_update":{"step_type":"finish"}}`,
		`{"event":"result","result":{"num_turns":2}}` + "\n" + `{"event":"result","result":{"num_turns":3}}`,
	} {
		a, err := agyReviewAnswer(Request{Review: true, Settings: Settings{Provider: "antigravity"}}, process.Result{Started: true, Out: out}, nil)
		if err == nil || a.Usage.Calls != nil {
			t.Fatalf("ambiguous terminal: calls=%v err=%v", a.Usage.Calls, err)
		}
	}
	for _, out := range []string{
		`{"event":"result","result":{"status":"ERROR","num_turns":4}}`,
		`{"event":"result","result":{"status":"SUCCESS","num_turns":4,"response":"invalid"}}`,
		`{"event":"result","result":{"status":"SUCCESS","num_turns":4,"denied_actions":["read_file"]}}`,
	} {
		a, err := agyReviewAnswer(Request{Review: true, Settings: Settings{Provider: "antigravity"}}, process.Result{Started: true, Out: out}, nil)
		if err == nil || a.Usage.Calls == nil || *a.Usage.Calls != 4 {
			t.Fatalf("rejected terminal: calls=%v err=%v", a.Usage.Calls, err)
		}
	}
}
