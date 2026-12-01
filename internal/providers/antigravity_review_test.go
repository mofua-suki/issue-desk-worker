package providers

import (
	"strings"
	"testing"

	"issue-desk-worker/internal/process"
)

const agyFixtureAnswer = `{"decision":"approve","summary":"isolated fixture","breaking":false,"tooLarge":false,"findings":[],"findingKinds":[],"findingSeverities":[],"findingSpecs":[],"followups":[],"improvements":[],"postMergeChecks":[],"userJudgments":[],"resolvableUncertainties":[]}`

func TestAntigravityReviewAcceptsOnlyCleanStructuredResult(t *testing.T) {
	const answer = agyFixtureAnswer
	const cleanResult = `{"event":"result","result":{"status":"SUCCESS","response":"synthetic review","structured_output":` + answer + `}}`
	const cleanSteps = `{"event":"init"}` + "\n" +
		`{"event":"step_update","step_update":{"step_type":"user_input"}}` + "\n" +
		`{"event":"step_update","step_update":{"step_type":"agent_response","tool_info":null,"subagent_info":null}}` + "\n" +
		`{"event":"step_update","step_update":{"step_type":"finish"}}` + "\n"
	for _, tc := range []struct {
		name, out, stderr string
		accept            bool
	}{
		{name: "clean with terminal message", out: "Starting Antigravity\n" + cleanSteps + cleanResult, accept: true},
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
