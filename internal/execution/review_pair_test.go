package execution

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"

	"issue-desk-worker/internal/fleetconfig"
	"issue-desk-worker/internal/journal"
	"issue-desk-worker/internal/providers"
)

func TestReviewPairRoutesBothSessions(t *testing.T) {
	for _, tc := range []struct {
		implementation string
		disabled       []string
		want           [2]string
	}{
		{"antigravity", nil, [2]string{"codex", "claude"}},
		{"codex", nil, [2]string{"claude", "antigravity"}},
		{"claude", nil, [2]string{"codex", "antigravity"}},
		{"antigravity", []string{"claude"}, [2]string{"codex", "antigravity"}},
		{"antigravity", []string{"codex", "claude"}, [2]string{"antigravity", "antigravity"}},
		{"claude", []string{"antigravity", "codex"}, [2]string{"claude", "claude"}},
		{"codex", []string{"antigravity", "claude"}, [2]string{"codex", "codex"}},
	} {
		t.Run(tc.implementation+"-"+string(encode(tc.disabled)), func(t *testing.T) {
			f := antigravityPipeline(t, false)
			cfg := f.Executor.Config
			cfg.SelectedProviders = []string{"codex", "claude", "antigravity"}
			f.Executor.Config = cfg
			fresh := cfg
			fresh.Settings = map[string]fleetconfig.Setting{}
			for _, name := range tc.disabled {
				fresh.Settings["providerDisable."+name] = fleetconfig.Setting{Value: json.RawMessage(`{"until":"2099-01-01T00:00:00Z"}`)}
			}
			f.Executor.settingsSnapshot = &settingsSnapshot{config: fresh}
			var calls []string
			f.Executor.Call = func(_ context.Context, request providers.Request) (providers.Answer, error) {
				if !request.Review || !request.Policy.ReadOnly || request.Session != "" || request.OnSession != nil || request.Prompt != "review" {
					t.Fatal("独立した読み取り専用の呼び出しではありません")
				}
				calls = append(calls, request.Settings.Provider)
				result := `{"decision":"approve","summary":"承認","findings":[],"findingKinds":[],"findingSeverities":[]}`
				if len(calls) == 2 {
					result = `{"decision":"hold","summary":"要修正","findings":["回帰"],"findingKinds":["regression"],"findingSeverities":["must"]}`
				}
				return providers.Answer{JSON: json.RawMessage(result), Outcome: "completed"}, nil
			}
			r := &journal.Record{ID: 1, Repo: "owner/project", Issue: 7, Provider: tc.implementation, Tree: f.root, Session: "implement", Runs: 1}
			answer, err := f.Executor.callReviewPair(t.Context(), Descriptor{}, r, "review", nil, "diff", false)
			if err != nil || !reflect.DeepEqual(calls, tc.want[:]) || r.Session != "implement" || len(r.Usage) != 2 {
				t.Fatalf("calls=%v usage=%d session=%s err=%v", calls, len(r.Usage), r.Session, err)
			}
			review, _ := normalizeReview(answer.JSON)
			if review.Approved() || len(review.Findings) != 1 || review.Findings[0] != "回帰" {
				t.Fatalf("2回目の指摘がレビューの結果にありません: %+v", review)
			}
		})
	}
}

func TestReviewPairResumeUsesCompletedSlotAndCurrentSettings(t *testing.T) {
	f := antigravityPipeline(t, false)
	f.Executor.settingsSnapshot = &settingsSnapshot{config: f.Executor.Config}
	r := &journal.Record{ID: 1, Repo: "owner/project", Issue: 7, Provider: "antigravity", Tree: f.root, Session: "implement", Runs: 1}
	var calls []string
	f.Executor.Call = func(_ context.Context, req providers.Request) (providers.Answer, error) {
		calls = append(calls, req.Settings.Provider)
		if req.Settings.Provider == "claude" {
			return providers.Answer{}, errors.New("review failed")
		}
		return providers.Answer{JSON: json.RawMessage(`{"decision":"approve","summary":"承認","findings":[],"findingKinds":[],"findingSeverities":[]}`), Outcome: "completed"}, nil
	}
	if _, err := f.Executor.callReviewPair(t.Context(), Descriptor{}, r, "review", nil, "diff", false); err == nil {
		t.Fatal("2回目が失敗したレビューを完了にしました")
	}
	saved, err := f.Executor.Store.Load(1)
	if err != nil {
		t.Fatal(err)
	}
	f.Executor.settingsSnapshot.config.Settings = map[string]fleetconfig.Setting{
		"providerDisable.claude": {Value: json.RawMessage(`{"until":"2099-01-01T00:00:00Z"}`)},
	}
	answer, err := f.Executor.callReviewPair(t.Context(), Descriptor{}, saved, "review", nil, "diff", false)
	if err != nil || !slices.Equal(calls, []string{"codex", "claude", "antigravity"}) {
		t.Fatalf("再開後の呼び出し: %v %v", calls, err)
	}
	var result struct {
		Providers []string `json:"reviewProviders"`
	}
	if err := json.Unmarshal(answer.JSON, &result); err != nil || !slices.Equal(result.Providers, []string{"codex", "antigravity"}) {
		t.Fatalf("完了したレビュー実行先: %v %v", result.Providers, err)
	}
}

func TestPairPolicyRunsBothReviewersBeforePublishing(t *testing.T) {
	f := antigravityPipeline(t, false)
	f.Executor.Config.Review.PairEnabled = true
	fresh := f.Executor.Config
	fresh.Settings = map[string]fleetconfig.Setting{
		"providerDisable.claude": {Value: json.RawMessage(`{"until":"2099-01-01T00:00:00Z"}`)},
	}
	f.Executor.settingsSnapshot = &settingsSnapshot{config: fresh}
	state, err := execute(f)
	if err != nil || state.Status != "merged" || !slices.Equal(f.Calls, []string{"antigravity", "codex", "antigravity"}) {
		t.Fatalf("state=%s calls=%v err=%v", state.Status, f.Calls, err)
	}
	var result struct {
		Review struct {
			Providers []string `json:"reviewProviders"`
		} `json:"review"`
	}
	if err := json.Unmarshal(state.Result, &result); err != nil || !slices.Equal(result.Review.Providers, []string{"codex", "antigravity"}) {
		t.Fatalf("結果に独立レビューの2回がありません: %v %v", result.Review.Providers, err)
	}
}
