package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"issue-desk-worker/internal/intake"
	"issue-desk-worker/internal/journal"
	"issue-desk-worker/internal/providers"
)

func decodeViewMap(t *testing.T, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var view map[string]json.RawMessage
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("unmarshal view %s: %v", raw, err)
	}
	return view
}

func assertQuestionHoldCause(t *testing.T, raw json.RawMessage, want string) map[string]json.RawMessage {
	t.Helper()
	view := decodeViewMap(t, raw)
	gotRaw, exists := view["questionHoldCause"]
	if !exists {
		t.Fatalf("missing questionHoldCause (want %q) in view %s", want, raw)
	}
	if want == "" {
		if string(bytes.TrimSpace(gotRaw)) != "null" {
			t.Fatalf("questionHoldCause=%s, want null in view %s", gotRaw, raw)
		}
	} else {
		var got string
		if err := json.Unmarshal(gotRaw, &got); err != nil || got != want {
			t.Fatalf("questionHoldCause=%s (err=%v), want %q in view %s", gotRaw, err, want, raw)
		}
	}
	if count := strings.Count(string(raw), `"questionHoldCause"`); count != 1 {
		t.Fatalf("questionHoldCause key count=%d, want 1 in view %s", count, raw)
	}
	return view
}

func TestQuestionHoldCauseInFinish(t *testing.T) {
	store, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	e := &Executor{Store: store}

	questionResult := json.RawMessage(`{"status":"question","summary":"確認","questions":["AとBのどちらにしますか"]}`)
	completedWithQuestion := json.RawMessage(`{"status":"completed","summary":"確認","questions":["最終確認があります"]}`)
	prerequisiteResult := json.RawMessage(`{"status":"failed","summary":"前提不足","questions":[],"prerequisiteMissing":{"reason":"先行Issue未完了","artifacts":[{"artifact":"schema","repo":"owner/project","issue":1}]}}`)
	incompleteResult := json.RawMessage(`{"status":"failed","summary":"途中まで","questions":[],"incomplete":{"reason":"時間不足","completed":["調査"],"remaining":["実装"],"blocked":false}}`)
	completedResult := json.RawMessage(`{"status":"completed","summary":"完了","questions":[]}`)

	incompleteRecord := &journal.Record{ID: 1, Generation: 0}
	var incompleteImpl Implementation
	_ = json.Unmarshal(incompleteResult, &incompleteImpl)

	cases := []struct {
		name         string
		status       string
		reason       string
		wantReason   string
		result       json.RawMessage
		view         map[string]any
		wantCause    string
		keepViewKeys map[string]string
	}{
		{
			name:       "ai_question by status",
			status:     "held",
			reason:     "question",
			wantReason: "question",
			result:     questionResult,
			wantCause:  questionHoldCauseAIQuestion,
		},
		{
			name:       "ai_question by non-empty questions",
			status:     "held",
			reason:     "question",
			wantReason: "question",
			result:     completedWithQuestion,
			wantCause:  questionHoldCauseAIQuestion,
		},
		{
			name:       "prerequisite by prerequisite_missing reason",
			status:     "held",
			reason:     "prerequisite_missing",
			wantReason: "prerequisite_missing",
			result:     prerequisiteResult,
			wantCause:  questionHoldCausePrerequisite,
		},
		{
			name:       "prerequisite by repair result with question reason",
			status:     "held",
			reason:     "question",
			wantReason: "question",
			result:     prerequisiteResult,
			wantCause:  questionHoldCausePrerequisite,
		},
		{
			name:         "ai_incomplete keeps incompleteHold",
			status:       "held",
			reason:       "question",
			wantReason:   "question",
			result:       incompleteResult,
			view:         incompleteHoldView(incompleteRecord, incompleteImpl),
			wantCause:    questionHoldCauseAIIncomplete,
			keepViewKeys: map[string]string{"incompleteHold": `{"blocked":false,"continued":false}`},
		},
		{
			name:         "run_limit takes precedence over prior question result",
			status:       "held",
			reason:       "question",
			wantReason:   "question",
			result:       questionResult,
			view:         map[string]any{"implementationRunLimit": true},
			wantCause:    questionHoldCauseRunLimit,
			keepViewKeys: map[string]string{"implementationRunLimit": "true"},
		},
		{
			name:         "usage_limit takes precedence over prior incomplete result",
			status:       "held",
			reason:       "question",
			wantReason:   "question",
			result:       incompleteResult,
			view:         map[string]any{"implementationUsageStop": true},
			wantCause:    questionHoldCauseUsageLimit,
			keepViewKeys: map[string]string{"implementationUsageStop": "true"},
		},
		{
			name:         "environment takes precedence over prior question result",
			status:       "held",
			reason:       "question",
			wantReason:   "question",
			result:       questionResult,
			view:         map[string]any{"environment": true},
			wantCause:    questionHoldCauseEnvironment,
			keepViewKeys: map[string]string{"environment": "true"},
		},
		{
			name:       "provider_unassigned preserves caller value over prior result",
			status:     "held",
			reason:     "question",
			wantReason: "question",
			result:     questionResult,
			view:       map[string]any{"questionHoldCause": questionHoldCauseProviderUnassigned},
			wantCause:  questionHoldCauseProviderUnassigned,
		},
		{
			name:         "other when result is empty and view has releasePending",
			status:       "held",
			reason:       "question",
			wantReason:   "question",
			view:         map[string]any{"releasePending": true},
			wantCause:    questionHoldCauseOther,
			keepViewKeys: map[string]string{"releasePending": "true"},
		},
		{
			name:         "other when result is completed without questions",
			status:       "held",
			reason:       "question",
			wantReason:   "question",
			result:       completedResult,
			view:         map[string]any{"releasePending": true},
			wantCause:    questionHoldCauseOther,
			keepViewKeys: map[string]string{"releasePending": "true"},
		},
		{
			name:         "review_held clears questionHoldCause to null",
			status:       "held",
			reason:       "review_held",
			wantReason:   "review_held",
			result:       questionResult,
			view:         map[string]any{"releasePending": true},
			wantCause:    "",
			keepViewKeys: map[string]string{"releasePending": "true"},
		},
		{
			name:       "transfer error downgrade to review_held clears questionHoldCause to null",
			status:     "held",
			reason:     "question",
			wantReason: "review_held",
			result:     invalidTransferFixture(),
			view:       map[string]any{"questionHoldCause": questionHoldCauseProviderUnassigned},
			wantCause:  "",
		},
		{
			name:       "merged clears questionHoldCause to null",
			status:     "merged",
			reason:     "",
			wantReason: "",
			result:     completedResult,
			wantCause:  "",
		},
		{
			name:       "failed with environment clears questionHoldCause to null",
			status:     "failed",
			reason:     "",
			wantReason: "",
			result:     completedResult,
			view:       map[string]any{"environment": map[string]any{"kind": "permission", "autoRetry": false}},
			wantCause:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &journal.Record{ID: 1, Result: tc.result}
			state, err := e.finish(r, tc.status, tc.reason, "summary", tc.view)
			if err != nil {
				t.Fatalf("finish: %v", err)
			}
			if state.Status != tc.status || state.HoldReason != tc.wantReason {
				t.Fatalf("status=%q holdReason=%q, want status=%q holdReason=%q", state.Status, state.HoldReason, tc.status, tc.wantReason)
			}
			view := assertQuestionHoldCause(t, state.View, tc.wantCause)
			for key, wantVal := range tc.keepViewKeys {
				if string(view[key]) != wantVal {
					t.Fatalf("view[%q]=%s, want %s (full view=%s)", key, view[key], wantVal, state.View)
				}
			}
		})
	}

	t.Run("review_held after question hold clears questionHoldCause to null", func(t *testing.T) {
		r := &journal.Record{ID: 1, Result: questionResult}
		held, err := e.finish(r, "held", "question", "確認", nil)
		if err != nil {
			t.Fatalf("question finish: %v", err)
		}
		if held.Status != "held" || held.HoldReason != "question" {
			t.Fatalf("status=%q holdReason=%q, want held/question", held.Status, held.HoldReason)
		}
		assertQuestionHoldCause(t, held.View, questionHoldCauseAIQuestion)

		r.Result = completedResult
		reviewHeld, err := e.finish(r, "held", "review_held", "差し戻し", nil)
		if err != nil {
			t.Fatalf("review_held finish: %v", err)
		}
		if reviewHeld.Status != "held" || reviewHeld.HoldReason != "review_held" {
			t.Fatalf("status=%q holdReason=%q, want held/review_held", reviewHeld.Status, reviewHeld.HoldReason)
		}
		assertQuestionHoldCause(t, reviewHeld.View, "")
	})
}

func TestQuestionHoldCauseEntrypoints(t *testing.T) {
	t.Run("testCycle acceptReport", func(t *testing.T) {
		store, err := journal.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		e := &Executor{Store: store}
		cases := []struct {
			name      string
			result    json.RawMessage
			wantCause string
		}{
			{
				name:      "repair question status",
				result:    json.RawMessage(`{"status":"question","summary":"確認","questions":["どれを選びますか"]}`),
				wantCause: questionHoldCauseAIQuestion,
			},
			{
				name:      "repair incomplete",
				result:    json.RawMessage(`{"status":"failed","summary":"未完了","questions":[],"incomplete":{"reason":"途中","completed":["一部"],"remaining":["残り"],"blocked":false}}`),
				wantCause: questionHoldCauseAIIncomplete,
			},
			{
				name:      "repair prerequisite",
				result:    json.RawMessage(`{"status":"failed","summary":"前提不足","questions":[],"prerequisiteMissing":{"reason":"先行Issue未完了","artifacts":[{"artifact":"schema","repo":"owner/project","issue":1}]}}`),
				wantCause: questionHoldCausePrerequisite,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r := &journal.Record{ID: 1, Result: tc.result, Stage: "test_report"}
				c := &testCycle{e: e, ctx: context.Background(), r: r}
				state, done, err := c.acceptReport()
				if err != nil || !done || state == nil || state.Status != "held" || state.HoldReason != "question" {
					t.Fatalf("state=%+v done=%v err=%v", state, done, err)
				}
				assertQuestionHoldCause(t, state.View, tc.wantCause)
			})
		}
	})

	t.Run("completeImplementationReport", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			runLimit     int
			usageReason  string
			clearSession bool
			wantReason   string
			wantCause    string
			keepKey      string
		}{
			{name: "run_limit", runLimit: 1, wantReason: "question", wantCause: questionHoldCauseRunLimit, keepKey: "implementationRunLimit"},
			{name: "usage_limit", usageReason: "usage limit", wantReason: "question", wantCause: questionHoldCauseUsageLimit, keepKey: "implementationUsageStop"},
			{name: "review_held clears cause to null", clearSession: true, wantReason: "review_held"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e, r, d, tr := completionFixture(t)
				if tc.runLimit > 0 {
					e.Config.Assignments.ImplementationRunLimit = tc.runLimit
				}
				if tc.usageReason != "" {
					tr.reason = tc.usageReason
				}
				if tc.clearSession {
					r.Session = ""
				}
				state, err := e.completeImplementationReport(context.Background(), d, r, true)
				if err != nil || state == nil || state.Status != "held" || state.HoldReason != tc.wantReason {
					t.Fatalf("state=%+v err=%v", state, err)
				}
				view := assertQuestionHoldCause(t, state.View, tc.wantCause)
				if tc.keepKey != "" && string(view[tc.keepKey]) != "true" {
					t.Fatalf("missing %s in view %s", tc.keepKey, state.View)
				}
			})
		}
	})

	t.Run("execute run_limit and environment", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			runLimit  int
			setupCmd  []string
			wantCause string
			keepKey   string
		}{
			{name: "run_limit", runLimit: 0, wantCause: questionHoldCauseRunLimit, keepKey: "implementationRunLimit"},
			{name: "environment", runLimit: 4, setupCmd: []string{"/bin/sh", "-c", "exit 1"}, wantCause: questionHoldCauseEnvironment, keepKey: "environment"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newPipeline(t, "approve")
				f.Executor.Config.Assignments.ImplementationRunLimit = tc.runLimit
				if len(tc.setupCmd) > 0 {
					f.Executor.Config.Repositories[0].SetupCommand = tc.setupCmd
				}
				state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
				if err != nil || state.Status != "held" || state.HoldReason != "question" {
					t.Fatalf("state=%+v err=%v", state, err)
				}
				view := assertQuestionHoldCause(t, state.View, tc.wantCause)
				if string(view[tc.keepKey]) != "true" {
					t.Fatalf("missing %s in view %s", tc.keepKey, state.View)
				}
			})
		}
	})
}

func TestQuestionHoldCauseStableAcrossResendAndResume(t *testing.T) {
	t.Run("recover resends same questionHoldCause without changing it", func(t *testing.T) {
		store, err := journal.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		var sent []intake.State
		calls := 0
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				intake.State
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			sent = append(sent, body.State)
			calls++
			if calls == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":"invalid"}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		defer server.Close()
		api, err := intake.New(configBootstrap(server.URL), "idk_"+strings.Repeat("a", 43), server.Client().Transport)
		if err != nil {
			t.Fatal(err)
		}
		e := &Executor{Store: store, API: api}
		r := &journal.Record{
			ID:     4,
			Epoch:  8,
			Stage:  "implement_report",
			Result: json.RawMessage(`{"status":"question","summary":"確認","questions":["仕様を教えてください"]}`),
		}
		first, err := e.finish(r, "held", "question", "確認", nil)
		if err != nil {
			t.Fatal(err)
		}
		assertQuestionHoldCause(t, first.View, questionHoldCauseAIQuestion)
		for i := 0; i < 2; i++ {
			if err := e.Recover(context.Background()); err != nil {
				t.Fatalf("Recover #%d: %v", i+1, err)
			}
		}
		if len(sent) != 2 {
			t.Fatalf("sent=%d, want 2", len(sent))
		}
		for i, state := range sent {
			if !bytes.Equal(state.View, first.View) {
				t.Fatalf("resend #%d view changed:\ngot:  %s\nwant: %s", i+1, state.View, first.View)
			}
			assertQuestionHoldCause(t, state.View, questionHoldCauseAIQuestion)
		}
	})

	t.Run("resume from journal and same-generation resend preserve questionHoldCause", func(t *testing.T) {
		f := newPipeline(t, "approve")
		f.AllowUsage = true
		tr := completionAPI(t, f)
		base := f.Executor.Call
		calls := 0
		f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
			a, err := base(ctx, req)
			if req.Review {
				return a, err
			}
			calls++
			one := int64(1)
			a.Usage.Input, a.Usage.Output = &one, &one
			if calls == 1 {
				a.JSON = incompleteFixture()
				return a, err
			}
			var report map[string]any
			_ = json.Unmarshal(reportWith("status", "question"), &report)
			report["questions"] = []string{"判断してください"}
			a.JSON = encode(report)
			tr.refuseUsage = true
			return a, err
		}
		fence := func(context.Context) error { return nil }
		if _, err := f.Executor.Execute(context.Background(), f.Job, fence); err == nil || calls != 2 {
			t.Fatalf("first execute err=%v calls=%d", err, calls)
		}
		tr.refuseUsage = false
		f.Job.LeaseEpoch++
		f.CurrentLeaseEpoch = f.Job.LeaseEpoch
		resumed, err := f.Executor.Execute(context.Background(), f.Job, fence)
		if err != nil || calls != 2 || resumed.Status != "held" || resumed.HoldReason != "question" {
			t.Fatalf("resumed=%+v err=%v calls=%d", resumed, err, calls)
		}
		assertQuestionHoldCause(t, resumed.View, questionHoldCauseAIQuestion)

		// Without marking FinalReported, a same-generation redelivery replays the saved FinalState unchanged.
		f.Job.LeaseEpoch++
		f.CurrentLeaseEpoch = f.Job.LeaseEpoch
		resent, err := f.Executor.Execute(context.Background(), f.Job, fence)
		if err != nil || calls != 2 || !bytes.Equal(resent.View, resumed.View) {
			t.Fatalf("resent=%+v err=%v calls=%d", resent, err, calls)
		}
		assertQuestionHoldCause(t, resent.View, questionHoldCauseAIQuestion)
	})
}
