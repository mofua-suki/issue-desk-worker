package execution

import (
	"encoding/json"
	"strings"
	"testing"

	"issue-desk-worker/internal/gitwork"
	"issue-desk-worker/internal/journal"
)

// レビューへ渡す根拠の test は、合格なら出力・診断の抜粋を省いた要約にし、不合格・証拠不備は
// 出力を含めてそのまま渡す。合格の出力で独立レビューの入力が膨らむのを防ぎ、不合格の判断材料は残す。
func TestReviewPromptSummarizesOnlyPassedTest(t *testing.T) {
	output := strings.Repeat("ok  package/long-output\n", 200)
	cases := []struct {
		name       string
		test       TestResult
		wantOutput bool
	}{
		{"合格", TestResult{Passed: true, Command: []string{"sh", "scripts/verify.sh"}, Detail: "ラッパー経由などのため完了数を確認できません\n" + chromiumProbeWarning + "\n" + output, ElapsedMS: 12, Diagnostic: &TestDiagnostic{Source: "implementation", Head: "h", Base: "b", Reason: "passed", Excerpt: output}}, false},
		{"不合格", TestResult{Passed: false, Command: []string{"sh", "scripts/verify.sh"}, Detail: output, Diagnostic: &TestDiagnostic{Reason: "exit_code", Excerpt: output}}, true},
		{"証拠不備", TestResult{Passed: true, Command: []string{"sh", "scripts/verify.sh"}, Detail: output, Diagnostic: &TestDiagnostic{Reason: "evidence_rejected", Excerpt: output}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &journal.Record{Test: encode(tc.test)}
			prompt := reviewPrompt(Descriptor{}, "title", "body", r, gitwork.Snapshot{}, "diff")
			_, raw, ok := strings.Cut(prompt, "\n根拠(データ): ")
			if !ok {
				t.Fatal("根拠が無い")
			}
			var data struct {
				Test map[string]any `json:"test"`
			}
			if err := json.Unmarshal([]byte(raw), &data); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(raw, "package/long-output"); got != tc.wantOutput {
				t.Fatalf("出力の有無 %v: %v", got, data.Test)
			}
			if data.Test["passed"] != tc.test.Passed {
				t.Fatalf("合否: %v", data.Test)
			}
			if !tc.wantOutput {
				diag, _ := data.Test["diagnostic"].(map[string]any)
				if diag["head"] != "h" || diag["base"] != "b" || data.Test["elapsedMs"] != float64(12) {
					t.Fatalf("照合した版・所要時間: %v", data.Test)
				}
				// 実行環境の制限（ブラウザ試験の省略・完了数の未確認）はレビューが判断に使うので残す。
				detail, _ := data.Test["detail"].(string)
				if !strings.Contains(detail, chromiumProbeWarning) || !strings.Contains(detail, "完了数を確認できません") {
					t.Fatalf("注記: %q", detail)
				}
			}
		})
	}
}
