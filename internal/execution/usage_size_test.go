package execution

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"issue-desk-worker/internal/jobspec"
	"issue-desk-worker/internal/providers"
)

// 独立レビューの使用量の行に、渡した差分のファイル数・変更行数とプロンプトの大きさを残す。
// 受付の集計（行数・ファイル数あたりのレビュー費用）が「不明」にならないようにする。
func TestReviewUsageRecordsDiffAndPromptSize(t *testing.T) {
	s := &limitServer{}
	e, r := limitExecutor(t, s)
	// 中身が "--- " や "++ " で始まる行も変更行として数える。
	diff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,3 @@\n-old\n+new\n context\n--- sql comment\ndiff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -0,0 +1,2 @@\n+added\n+++ plus\n"
	ctx := withReviewDiffSize(context.Background(), []string{"a.go", "b.go"}, diff)
	answer := providers.Answer{Outcome: "completed"}
	if err := e.recordUsage(r, Descriptor{Descriptor: jobspec.Descriptor{Repo: "o/r", Issue: 1}}, providers.Settings{Provider: "claude"}, "独立レビュー", answer, callUsageSize(ctx, "プロンプト", true)); err != nil {
		t.Fatal(err)
	}
	if err := e.recordUsage(r, Descriptor{Descriptor: jobspec.Descriptor{Repo: "o/r", Issue: 1}}, providers.Settings{Provider: "codex"}, "実装", answer, callUsageSize(ctx, "abc", false)); err != nil {
		t.Fatal(err)
	}
	saved, err := e.Store.Load(1)
	if err != nil || len(saved.Usage) != 2 {
		t.Fatal(saved, err)
	}
	var review, implementation map[string]any
	_ = json.Unmarshal(saved.Usage[0], &review)
	_ = json.Unmarshal(saved.Usage[1], &implementation)
	if review["reviewDiffFiles"] != float64(2) || review["reviewDiffLines"] != float64(5) || review["promptTotalBytes"] != float64(len("プロンプト")) {
		t.Fatalf("review row: %v", review)
	}
	if implementation["promptTotalBytes"] != float64(3) || implementation["reviewDiffFiles"] != nil || implementation["reviewDiffLines"] != nil {
		t.Fatalf("implementation row: %v", implementation)
	}
}

// 独立レビューの使用量の行に、正規化前の回答の指摘ごとの種類と重大度を残す。受付の手戻り
// 統計（findingSeverities）がレビューの指摘の内訳を「不明」でなく数えられるようにする。
// 数の合わない回答・受付が受け付けない値は欄を書かず、使用量の送信が拒否されないようにする。
func TestReviewUsageRecordsFindingSeverities(t *testing.T) {
	cases := []struct {
		name   string
		answer string
		want   any
		has    bool
	}{
		{"指摘あり", `{"decision":"approve","findings":["a","b"],"findingKinds":["regression","security"],"findingSeverities":["minor","must"]}`, []any{map[string]any{"kind": "regression", "severity": "minor"}, map[string]any{"kind": "security", "severity": "must"}}, true},
		{"指摘なし", `{"decision":"approve","findings":[],"findingKinds":[],"findingSeverities":[]}`, []any{}, true},
		{"数の不一致", `{"findings":["a"],"findingKinds":["other"],"findingSeverities":[]}`, nil, false},
		{"未知の種類", `{"findings":["a"],"findingKinds":["style"],"findingSeverities":["minor"]}`, nil, false},
		{"欄なし", `{"decision":"approve"}`, nil, false},
		{"回答なし", ``, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &limitServer{}
			e, r := limitExecutor(t, s)
			d := Descriptor{Descriptor: jobspec.Descriptor{Repo: "o/r", Issue: 1}}
			answer := providers.Answer{Outcome: "completed", JSON: json.RawMessage(tc.answer)}
			if err := e.recordUsage(r, d, providers.Settings{Provider: "claude"}, "独立レビュー", answer, callUsageSize(context.Background(), "p", true)); err != nil {
				t.Fatal(err)
			}
			if err := e.recordUsage(r, d, providers.Settings{Provider: "codex"}, "実装", answer, callUsageSize(context.Background(), "p", false)); err != nil {
				t.Fatal(err)
			}
			saved, err := e.Store.Load(1)
			if err != nil || len(saved.Usage) != 2 {
				t.Fatal(saved, err)
			}
			var review, implementation map[string]any
			_ = json.Unmarshal(saved.Usage[0], &review)
			_ = json.Unmarshal(saved.Usage[1], &implementation)
			got, has := review["reviewFindingSeverities"]
			if has != tc.has || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("review row: %v", review)
			}
			if _, has := implementation["reviewFindingSeverities"]; has {
				t.Fatalf("implementation row: %v", implementation)
			}
		})
	}
}
