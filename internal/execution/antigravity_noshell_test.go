package execution

import (
	"context"
	"encoding/json"
	"fmt"
	"issue-desk-worker/internal/intake"
	"issue-desk-worker/internal/providers"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func failureSummary(t *testing.T, out intake.State) string {
	t.Helper()
	var result struct {
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal(out.Result, &result); err != nil {
		t.Fatal(err)
	}
	return result.Summary
}

// The stub plays a model that tries a command unless told the session cannot
// run one, so only a prompt carrying the statement lets Antigravity finish.
// Codex and Claude never receive it.
func TestImplementationNoShellStatementReachesOnlyAntigravity(t *testing.T) {
	for _, provider := range []string{"antigravity", "codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			var f *pipelineFixture
			if provider == "antigravity" {
				agyHoldFixture(t)
				// One turn without a reminder passes no reimplementation usage gate.
				f = antigravityPipeline(t, false)
			} else {
				f = newPipeline(t, "approve")
				var d Descriptor
				_ = json.Unmarshal(f.Job.Raw, &d)
				d.Provider = provider
				f.Job.Raw = encode(d)
			}
			original := f.Executor.Call
			implementations := 0
			f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
				if req.Review {
					return original(ctx, req)
				}
				implementations++
				if req.Settings.Provider != provider {
					t.Fatalf("implemented by %s, want %s", req.Settings.Provider, provider)
				}
				// What a model must be told, independent of the shipped wording's other parts.
				statements := []string{"コマンド（シェル）を実行できません", "ファイルの読み取り・検索・編集の道具だけで作業", "実装担当が流すものではありません"}
				told := true
				for _, statement := range statements {
					has := strings.Contains(req.Prompt, statement)
					if req.Settings.Provider != "antigravity" && has {
						t.Fatalf("provider=%s received %q", req.Settings.Provider, statement)
					}
					told = told && has
				}
				if req.Settings.Provider == "antigravity" && !told {
					a := agyMeasured(deniedRaw(map[string]any{"action": "command", "display_name": "RunCommand"}))
					a.JSON = nil
					return a, fmt.Errorf("応答エラー: %w", providers.ErrAntigravityNoAnswer)
				}
				return original(ctx, req)
			}
			out, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil || out.Status != "merged" || implementations != 1 {
				t.Fatal(out, err, implementations)
			}
		})
	}
}

// An answerless run without reported denied actions is not reminded and fails
// with its reason code and the running Worker commit, though the CLI reported
// SUCCESS.
func TestAntigravityAnswerlessFailureNamesReasonAndWorker(t *testing.T) {
	agyHoldFixture(t)
	f := antigravityPipeline(t, false)
	f.Executor.Revision = "59a2e1436811de6e025a808b2ff3b288a61133ce"
	calls := 0
	f.Executor.Call = func(_ context.Context, req providers.Request) (providers.Answer, error) {
		calls++
		if req.Review {
			t.Fatal("独立レビューへ進みました")
		}
		_ = os.Remove(filepath.Join(req.Policy.Tree, "feature.txt"))
		a := agyMeasured()
		a.JSON = nil
		return a, fmt.Errorf("応答エラー: %w: keys=response,status status=SUCCESS excerpt=", providers.ErrAntigravityNoAnswer)
	}
	out, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil || out.Status != "failed" || calls != 1 || !strings.HasPrefix(failureSummary(t, out), "理由コード=agy_no_answer Worker="+f.Executor.Revision) {
		t.Fatal(out, err, calls)
	}
}

// The reason code after the reminder describes the reminder turn: one that ends
// answerless without denied actions is agy_no_answer_after_reminder.
func TestAntigravityReminderTurnDecidesReasonCode(t *testing.T) {
	agyHoldFixture(t)
	f := antigravityPipeline(t)
	f.Executor.Revision = "59a2e1436811de6e025a808b2ff3b288a61133ce"
	calls := 0
	f.Executor.Call = func(_ context.Context, req providers.Request) (providers.Answer, error) {
		calls++
		if req.Review {
			t.Fatal("独立レビューへ進みました")
		}
		_ = os.Remove(filepath.Join(req.Policy.Tree, "feature.txt"))
		a := agyMeasured()
		if calls == 1 {
			a = agyMeasured(deniedRaw(map[string]any{"action": "command", "display_name": "RunCommand"}))
		}
		a.JSON = nil
		return a, fmt.Errorf("応答エラー: %w", providers.ErrAntigravityNoAnswer)
	}
	out, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil || out.Status != "failed" || calls != 2 || !strings.HasPrefix(failureSummary(t, out), "理由コード=agy_no_answer_after_reminder Worker="+f.Executor.Revision) {
		t.Fatal(out, err, calls)
	}
}
