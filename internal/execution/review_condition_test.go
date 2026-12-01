package execution

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"issue-desk-worker/internal/providers"
)

func TestChangedInputReviewExecution(t *testing.T) {
	for _, tc := range []struct {
		name, kind, group, status, extra string
		held                             bool
	}{
		{"same condition", "acceptance", "日時の受入条件", "resolved_different_input", "", true},
		{"same condition other", "other", "日時の受入条件", "resolved_different_input", "", true},
		{"different condition", "acceptance", "別の受入条件", "resolved_different_input", "", false},
		{"security", "security", "日時の受入条件", "resolved_different_input", "", false},
		{"data", "data", "日時の受入条件", "resolved_different_input", "", false},
		{"missing resolution", "acceptance", "日時の受入条件", "", "", false},
		{"missing condition", "acceptance", "", "resolved_different_input", "", false},
		{"regression", "regression", "日時の受入条件", "resolved_different_input", "", false},
		{"mixed security", "acceptance", "日時の受入条件", "resolved_different_input", "security", false},
		{"mixed data", "acceptance", "日時の受入条件", "resolved_different_input", "data", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPipeline(t, "approve")
			f.AllowUsage = true
			original := f.Executor.Call
			reviews, implementations := 0, 0
			f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
				a, err := original(ctx, req)
				if !req.Review {
					implementations++
					if implementations > 1 {
						if err := os.WriteFile(filepath.Join(req.Policy.Tree, "revision.txt"), []byte{byte(implementations)}, 0600); err != nil {
							t.Fatal(err)
						}
					}
					return a, err
				}
				reviews++
				if reviews > 2 {
					return a, err
				}
				kind, problem, group := "acceptance", "小数時刻を受け付けない", "日時の受入条件"
				if reviews == 2 {
					kind, problem, group = tc.kind, "うるう秒を受け付けない", tc.group
				}
				a.JSON = secondReviewResponse(kind, problem)
				a.JSON = changeSecondReview(a.JSON, "findingSpecs", []reviewFindingSpec{{Group: group, Problem: problem, Expected: "日時を受け付ける", Test: "確認手段 X"}})
				if reviews == 2 && tc.status != "" {
					a.JSON = changeSecondReview(a.JSON, "previousFindings", []any{map[string]any{"index": 0, "status": tc.status, "current": 0}})
				}
				if reviews == 2 && tc.extra != "" {
					a.JSON = changeSecondReview(a.JSON, "findings", []string{problem, "新しい保護対象の問題"})
					a.JSON = changeSecondReview(a.JSON, "findingKinds", []string{kind, tc.extra})
					a.JSON = changeSecondReview(a.JSON, "findingSeverities", []string{"must", "must"})
					a.JSON = changeSecondReview(a.JSON, "findingSpecs", []reviewFindingSpec{{Group: group, Problem: problem, Expected: "日時を受け付ける", Test: "確認手段 X"}, {Problem: "新しい保護対象の問題", Expected: "保護する", Test: "保護の検証"}})
				}
				return a, err
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if tc.held {
				if state.Status != "held" || state.HoldReason != "review_held" || reviews != 2 || implementations != 2 || !strings.Contains(string(state.Result), "解釈") {
					t.Fatalf("state=%+v reviews=%d implementations=%d", state, reviews, implementations)
				}
			} else if state.Status != "merged" || reviews != 3 || implementations != 3 {
				t.Fatalf("state=%+v reviews=%d implementations=%d", state, reviews, implementations)
			}
		})
	}
}
