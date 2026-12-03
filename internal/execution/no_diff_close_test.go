package execution

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"issue-desk-worker/internal/providers"
)

func TestNoDiffCloseReview(t *testing.T) {
	for _, tc := range []struct {
		name                string
		evidence            []acceptanceEvidence
		unmet, improvements []string
		summary             string
		wantClose           bool
	}{
		{name: "complete", evidence: []acceptanceEvidence{{Criterion: "README.mdがある", Evidence: "README.md:1"}}, wantClose: true},
		{name: "unchanged settings", evidence: []acceptanceEvidence{{Criterion: "README.mdがある", Evidence: "README.md:1"}}, summary: "設定は変更しない", wantClose: true},
		{name: "intentional no save", evidence: []acceptanceEvidence{{Criterion: "ログを保存しない", Evidence: "README.md:1"}}, summary: "ログを保存しない", wantClose: true},
		{name: "unclassified", evidence: []acceptanceEvidence{{Criterion: "画面機能を実装する", Evidence: "README.md:1"}}, summary: "画面機能は実装されていません"},
		{name: "uncertain", evidence: []acceptanceEvidence{{Criterion: "README.mdがある", Evidence: "README.md:1"}}, summary: "依頼への影響は未確認"},
		{name: "missing", evidence: []acceptanceEvidence{{Criterion: "feature.txtを生成する", Evidence: ""}}},
		{name: "nonexistent", evidence: []acceptanceEvidence{{Criterion: "feature.txtを生成する", Evidence: "feature.txt:1"}}},
		{name: "omitted", evidence: []acceptanceEvidence{{Criterion: "README.mdがある", Evidence: "README.md:1"}}},
		{name: "unmet", evidence: []acceptanceEvidence{{Criterion: "README.mdがある", Evidence: "README.md:1"}}, unmet: []string{"feature.txtを生成する"}},
		{name: "improvement", evidence: []acceptanceEvidence{{Criterion: "描画と進行と保存の機能がある", Evidence: "README.md:1"}}, improvements: []string{"なぞる連続塗り・拡大縮小・スクロールがない", "一時停止・等倍・倍速とリアルタイム進行がない", "localStorage に保存・復元しない"}},
		{name: "summary", evidence: []acceptanceEvidence{{Criterion: "README.mdがある", Evidence: "README.md:1"}}, summary: "完成版の画面機能は未実装です"},
		{name: "summary polite", evidence: []acceptanceEvidence{{Criterion: "画面機能を実装する", Evidence: "README.md:1"}}, summary: "画面機能は実装されていません"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPipeline(t, "approve")
			f.AllowUsage = true
			f.Executor.Config.Repositories[0].TestCommand = fixtureShellCommand(f, "true")
			patches, implementations := 0, 0
			f.GiteaOverride = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/api/v1/repos/owner/project/issues/7" {
					return false
				}
				if r.Method == "PATCH" {
					patches++
					fmt.Fprint(w, `{"state":"closed"}`)
					return true
				}
				body := "受入条件: README.mdがある"
				if tc.name == "missing" || tc.name == "nonexistent" {
					body = "受入条件: feature.txtを生成する"
				} else if tc.name == "summary polite" || tc.name == "unclassified" {
					body = "受入条件: 画面機能を実装する"
				} else if tc.name == "improvement" {
					body = "受入条件: 描画と進行と保存の機能がある"
				} else if tc.name == "intentional no save" {
					body = "受入条件: ログを保存しない"
				} else if tc.name == "omitted" {
					body = "## 受入条件\n- README.mdがある\n### 新規ファイル\n- feature.txtを生成する"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"number": 7, "title": "Implement feature", "body": body, "state": "open", "user": map[string]string{"login": "issue-desk-intake"}})
				return true
			}
			original := f.Executor.Call
			f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
				a, err := original(ctx, req)
				if !req.Review {
					implementations++
					if implementations == 1 {
						if err := os.Remove(filepath.Join(req.Policy.Tree, "feature.txt")); err != nil {
							t.Fatal(err)
						}
					} else {
						want := map[string]string{"missing": "feature.txtを生成する", "omitted": "feature.txtを生成する", "summary polite": "画面機能を実装する", "improvement": "描画と進行と保存の機能がある"}[tc.name]
						if want != "" && !strings.Contains(req.Prompt, want) {
							t.Error("未達条件が実装に渡っていない")
						}
					}
					return a, err
				}
				if implementations == 1 {
					var v map[string]any
					if err := json.Unmarshal(a.JSON, &v); err != nil {
						t.Fatal(err)
					}
					v["acceptanceEvidence"] = tc.evidence
					v["acceptanceUnmet"] = tc.unmet
					v["improvements"] = tc.improvements
					if tc.name == "improvement" {
						observations := []acceptanceObservation{{Text: "検査結果", Status: "other"}}
						for _, note := range tc.improvements {
							observations = append(observations, acceptanceObservation{Text: note, Status: "unmet", Criterion: "描画と進行と保存の機能がある"})
						}
						v["acceptanceObservations"] = observations
					}
					if tc.summary != "" {
						v["summary"] = tc.summary
						if tc.name == "unchanged settings" || tc.name == "intentional no save" {
							v["acceptanceObservations"] = []acceptanceObservation{{Text: tc.summary, Status: "other"}}
						} else if tc.name == "summary polite" {
							v["acceptanceObservations"] = []acceptanceObservation{{Text: tc.summary, Status: "unmet", Criterion: "画面機能を実装する"}}
						} else if tc.name == "uncertain" {
							v["acceptanceObservations"] = []acceptanceObservation{{Text: tc.summary, Status: "uncertain"}}
						}
					}
					a.JSON = encode(v)
				}
				return a, err
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantClose {
				if patches != 1 || state.Status != "merged" || implementations != 1 {
					t.Fatalf("state=%s patches=%d implementations=%d", state.Status, patches, implementations)
				}
				return
			}
			if patches != 0 || implementations < 2 {
				t.Fatalf("state=%+v patches=%d implementations=%d", state, patches, implementations)
			}
		})
	}
}

func TestNoDiffClosePendingPlan(t *testing.T) {
	for _, kind := range []string{"external_check", "report_comment"} {
		t.Run(kind, func(t *testing.T) {
			f := newPipeline(t, "approve")
			f.AllowUsage = true
			f.Executor.Config.Repositories[0].TestCommand = fixtureShellCommand(f, "true")
			f.Executor.Config.Repositories[0].AutoMerge = false
			var d Descriptor
			if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
				t.Fatal(err)
			}
			owner := "controller"
			if kind == "report_comment" {
				owner = "reporter"
			}
			d.View["executionPlanSHA"] = encode(strings.Repeat("a", 64))
			d.View["executionPlan"] = encode(executionPlan{Version: 1, Requirements: []executionRequirement{
				{ID: "code", Criterion: "READMEがある", Owner: "implementer", Method: "確認", Expected: "存在", EvidenceKind: "fixed_test"},
				{ID: "external", Criterion: "外部確認", Owner: owner, Method: "確認", Expected: "成功", EvidenceKind: kind},
			}})
			f.Job.Raw = encode(d)
			patches, implementations := 0, 0
			f.GiteaOverride = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/api/v1/repos/owner/project/issues/7" && r.Method == "PATCH" {
					patches++
					fmt.Fprint(w, `{"state":"closed"}`)
					return true
				}
				return false
			}
			original := f.Executor.Call
			f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
				a, err := original(ctx, req)
				if !req.Review {
					implementations++
					if implementations == 1 {
						if err := os.Remove(filepath.Join(req.Policy.Tree, "feature.txt")); err != nil {
							t.Fatal(err)
						}
					}
					return a, err
				}
				var v map[string]any
				if err := json.Unmarshal(a.JSON, &v); err != nil {
					t.Fatal(err)
				}
				v["acceptanceEvidence"] = []acceptanceEvidence{{Criterion: "code", Evidence: "README.md:1"}, {Criterion: "external", Evidence: "README.md:1"}}
				a.JSON = encode(v)
				return a, err
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil || patches != 0 || implementations < 2 || state.Status == "merged" {
				t.Fatalf("state=%s patches=%d implementations=%d err=%v", state.Status, patches, implementations, err)
			}
		})
	}
}

func TestNoDiffCloseRecoveryRejectsUnmetEvidence(t *testing.T) {
	for _, kind := range []string{"missing", "unmet", "improvement", "summary", "target", "request"} {
		t.Run(kind, func(t *testing.T) {
			f, calls, patches, _ := noDiffInterrupted(t)
			before := *calls
			r, err := f.Executor.Store.Load(1)
			if err != nil {
				t.Fatal(err)
			}
			var review map[string]any
			if err := json.Unmarshal(r.ReviewBaseline.Review, &review); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "missing":
				review["acceptanceEvidence"] = []any{}
			case "unmet":
				review["acceptanceUnmet"] = []string{"新規ファイルが不足"}
			case "improvement":
				review["improvements"] = []string{"localStorage に保存・復元しない"}
				review["acceptanceObservations"] = []acceptanceObservation{{Text: "検査結果", Status: "other"}, {Text: "localStorage に保存・復元しない", Status: "unmet", Criterion: "README.mdがある"}}
			case "summary":
				review["summary"] = "画面は未実装です"
				review["acceptanceObservations"] = []acceptanceObservation{{Text: "画面は未実装です", Status: "unmet", Criterion: "README.mdがある"}}
			case "target":
				r.Base = strings.Repeat("a", 40)
				r.NoDiffClose.Base = r.Base
			case "request":
				r.NoDiffClose.RequestHash = strings.Repeat("b", 64)
			}
			r.ReviewBaseline.Review = encode(review)
			r.ReviewBaseline.ReviewHash = digestReviewJSON(r.ReviewBaseline.Review)
			if err := f.Executor.Store.Save(r); err != nil {
				t.Fatal(err)
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil || state.Status == "merged" || *calls != before || *patches != 1 {
				t.Fatalf("state=%s calls=%d patches=%d err=%v", state.Status, *calls, *patches, err)
			}
		})
	}
}

func TestNoDiffCloseRecoveryWithDeferredImprovement(t *testing.T) {
	for _, unmet := range []bool{false, true} {
		t.Run(fmt.Sprintf("unmet=%t", unmet), func(t *testing.T) {
			f, calls, patches, _ := noDiffInterrupted(t)
			before := *calls
			r, err := f.Executor.Store.Load(1)
			if err != nil {
				t.Fatal(err)
			}
			if unmet {
				var current map[string]any
				if err := json.Unmarshal(r.ReviewBaseline.Review, &current); err != nil {
					t.Fatal(err)
				}
				current["improvements"] = []string{"READMEが不完全"}
				current["acceptanceObservations"] = []acceptanceObservation{{Text: "検査結果", Status: "other"}, {Text: "READMEが不完全", Status: "unmet", Criterion: "README.mdがある"}}
				r.ReviewBaseline.Review = encode(current)
			}
			prior := encode(Review{DeferredReviewItems: []followupProposalItem{{Problem: "過去の後続改善"}}})
			r.ReviewBaseline.Review = mergeRetainedReview(r.ReviewBaseline.Review, prior)
			r.ReviewBaseline.ReviewHash = digestReviewJSON(r.ReviewBaseline.Review)
			if err := f.Executor.Store.Save(r); err != nil {
				t.Fatal(err)
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil || (state.Status == "merged") == unmet || *calls != before || *patches != 1 {
				t.Fatalf("state=%s calls=%d patches=%d err=%v", state.Status, *calls, *patches, err)
			}
		})
	}
}

func TestNoDiffCloseSkippedReviewRequiresEvidence(t *testing.T) {
	for _, kind := range []string{"missing", "unmet", "improvement", "pending", "pending-report"} {
		t.Run(kind, func(t *testing.T) {
			f, _, patches, _ := noDiffInterrupted(t)
			f.AllowUsage = true
			original := f.Executor.Call
			f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
				a, err := original(ctx, req)
				if !req.Review && err == nil {
					if err := os.WriteFile(filepath.Join(req.Policy.Tree, "feature.txt"), []byte("accepted feature\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return a, err
			}
			r, err := f.Executor.Store.Load(1)
			if err != nil {
				t.Fatal(err)
			}
			var review map[string]any
			if err := json.Unmarshal(r.ReviewBaseline.Review, &review); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "missing":
				review["acceptanceEvidence"] = []any{}
			case "unmet":
				review["acceptanceUnmet"] = []string{"README.mdがない"}
			case "improvement":
				review["improvements"] = []string{"localStorage に保存・復元しない"}
				review["acceptanceObservations"] = []acceptanceObservation{{Text: "検査結果", Status: "other"}, {Text: "localStorage に保存・復元しない", Status: "unmet", Criterion: "README.mdがある"}}
			case "pending", "pending-report":
				var d Descriptor
				if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
					t.Fatal(err)
				}
				d.View["executionPlanSHA"] = encode(strings.Repeat("a", 64))
				kindOfEvidence, owner := "external_check", "controller"
				if kind == "pending-report" {
					kindOfEvidence, owner = "report_comment", "reporter"
				}
				d.View["executionPlan"] = encode(executionPlan{Version: 1, Requirements: []executionRequirement{
					{ID: "code", Criterion: "READMEがある", Owner: "implementer", Method: "確認", Expected: "存在", EvidenceKind: "fixed_test"},
					{ID: "external", Criterion: "画面を確認", Owner: owner, Method: "確認", Expected: "成功", EvidenceKind: kindOfEvidence},
				}})
				f.Job.Raw = encode(d)
				r.ReviewBaseline.RequestHash = reviewRequestHash(d, "Implement feature", "受入条件: README.mdがある")
				review["acceptanceEvidence"] = []acceptanceEvidence{{Criterion: "code", Evidence: "README.md:1"}, {Criterion: "external", Evidence: "README.md:1"}}
			}
			r.ReviewBaseline.Review = encode(review)
			r.ReviewBaseline.ReviewHash = digestReviewJSON(r.ReviewBaseline.Review)
			r.Stage = "review"
			r.FinalState = nil
			r.FinalReported = false
			r.NoDiffClose = nil
			if err := f.Executor.Store.Save(r); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.closed = false
			f.mu.Unlock()
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			r, err = f.Executor.Store.Load(1)
			if err != nil {
				t.Fatal(err)
			}
			skipped := false
			for _, round := range r.ReviewRounds {
				if round.Kind == "skipped" {
					skipped = true
				}
			}
			if !skipped || *patches != 1 || r.ReviewReworkRuns == 0 || f.CreatePosts != 1 {
				t.Fatalf("state=%s patches=%d skipped=%v reworks=%d prs=%d", state.Status, *patches, skipped, r.ReviewReworkRuns, f.CreatePosts)
			}
		})
	}
}

func TestNoDiffCloseRecoveryPendingPlan(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		passed bool
	}{{"external_check", false}, {"external_check", true}, {"report_comment", false}, {"report_comment", true}} {
		t.Run(fmt.Sprintf("%s-passed-%t", tc.kind, tc.passed), func(t *testing.T) {
			kind := tc.kind
			f, calls, patches, _ := noDiffInterrupted(t)
			before := *calls
			r, err := f.Executor.Store.Load(1)
			if err != nil {
				t.Fatal(err)
			}
			var d Descriptor
			if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
				t.Fatal(err)
			}
			owner := "controller"
			if kind == "report_comment" {
				owner = "reporter"
			}
			d.View["executionPlanSHA"] = encode(strings.Repeat("a", 64))
			d.View["executionPlan"] = encode(executionPlan{Version: 1, Requirements: []executionRequirement{{ID: "external", Criterion: "外部確認", Owner: owner, Method: "確認", Expected: "成功", EvidenceKind: kind}}})
			if tc.passed {
				d.View["executionReceipts"] = encode([]map[string]any{{"requirement": "external", "generation": d.Generation, "recordID": "receipt-1", "planSHA": strings.Repeat("a", 64), "head": r.Head, "status": "passed", "source": owner, "detail": "対象版の確認済み"}})
			}
			f.Job.Raw = encode(d)
			f.CurrentView = d.View
			hash := reviewRequestHash(d, "Implement feature", "受入条件: README.mdがある")
			r.ReviewBaseline.RequestHash = hash
			r.NoDiffClose.RequestHash = hash
			var review map[string]any
			if err := json.Unmarshal(r.ReviewBaseline.Review, &review); err != nil {
				t.Fatal(err)
			}
			review["acceptanceEvidence"] = []acceptanceEvidence{{Criterion: "external", Evidence: "README.md:1"}}
			r.ReviewBaseline.Review = encode(review)
			r.ReviewBaseline.ReviewHash = digestReviewJSON(r.ReviewBaseline.Review)
			if err := f.Executor.Store.Save(r); err != nil {
				t.Fatal(err)
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil || (state.Status == "merged") != tc.passed || *calls != before || *patches != 1 {
				t.Fatalf("state=%s calls=%d patches=%d err=%v", state.Status, *calls, *patches, err)
			}
		})
	}
}

func TestNoDiffCloseRecoveryRejectsChangedDefaultOrIssue(t *testing.T) {
	for _, kind := range []string{"default", "issue"} {
		t.Run(kind, func(t *testing.T) {
			f, calls, patches, _ := noDiffInterrupted(t)
			before := *calls
			if kind == "default" {
				source := filepath.Join(f.root, "source")
				if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("changed\n"), 0600); err != nil {
					t.Fatal(err)
				}
				f.git(source, "add", "README.md")
				f.git(source, "commit", "-m", "change default")
				f.git(source, "push", f.bare, "main")
			} else {
				previous := f.GiteaOverride
				f.GiteaOverride = func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method == "GET" && r.URL.Path == "/api/v1/repos/owner/project/issues/7" {
						fmt.Fprint(w, `{"number":7,"title":"Implement feature","body":"受入条件: 新しい条件","state":"closed"}`)
						return true
					}
					return previous(w, r)
				}
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil || state.Status == "merged" || *calls != before || *patches != 1 {
				t.Fatalf("state=%s calls=%d patches=%d err=%v", state.Status, *calls, *patches, err)
			}
		})
	}
}

func TestNoDiffCloseFixedTestEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, proof string
		close       bool
	}{{"passed", "TestFixtureEvidence", true}, {"not observed", "TestAbsent", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPipeline(t, "approve")
			f.AllowUsage = true
			source := filepath.Join(f.root, "source")
			if err := os.WriteFile(filepath.Join(source, "go.mod"), []byte("module example.invalid/fixture\n\ngo 1.22\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, "fixture_test.go"), []byte("package fixture\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestFixtureEvidence(t *testing.T) {\n\tb, err := os.ReadFile(\"README.md\")\n\tif err != nil || string(b) != \"project\\n\" {\n\t\tt.Fatal(err)\n\t}\n}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			f.git(source, "add", "go.mod", "fixture_test.go")
			f.git(source, "commit", "-m", "add fixed test")
			f.git(source, "push", f.bare, "main")
			f.Executor.Config.Repositories[0].TestCommand = fixtureShellCommand(f, "go test -v ./...")
			f.Executor.Config.Repositories[0].AutoMerge = false
			patches, implementations := 0, 0
			f.GiteaOverride = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/api/v1/repos/owner/project/issues/7" {
					return false
				}
				if r.Method == "PATCH" {
					patches++
					fmt.Fprint(w, `{"state":"closed"}`)
					return true
				}
				fmt.Fprint(w, `{"number":7,"title":"Implement feature","body":"受入条件: TestFixtureEvidenceが成功する","state":"open","user":{"login":"issue-desk-intake"}}`)
				return true
			}
			original := f.Executor.Call
			f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
				a, err := original(ctx, req)
				if !req.Review {
					implementations++
					if implementations == 1 {
						if err := os.Remove(filepath.Join(req.Policy.Tree, "feature.txt")); err != nil {
							t.Fatal(err)
						}
					}
					return a, err
				}
				var review map[string]any
				if err := json.Unmarshal(a.JSON, &review); err != nil {
					t.Fatal(err)
				}
				review["acceptanceEvidence"] = []acceptanceEvidence{{Criterion: "TestFixtureEvidenceが成功する", Evidence: tc.proof}}
				a.JSON = encode(review)
				return a, err
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if tc.close && (patches != 1 || state.Status != "merged") || !tc.close && (patches != 0 || implementations < 2 || state.Status == "merged") {
				t.Fatalf("state=%+v patches=%d implementations=%d", state, patches, implementations)
			}
		})
	}
}

func TestNoDiffCloseCompletedPlan(t *testing.T) {
	for _, variant := range []string{"unchanged", "receipt-revoked", "plan-changed", "revoked-during-close"} {
		t.Run(variant, func(t *testing.T) {
			f := newPipeline(t, "approve")
			f.Executor.Config.Repositories[0].TestCommand = fixtureShellCommand(f, "true")
			var d Descriptor
			if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
				t.Fatal(err)
			}
			sha := strings.Repeat("a", 64)
			head := f.git(f.root, "--git-dir", f.bare, "rev-parse", "refs/heads/main")
			d.View["executionPlanSHA"] = encode(sha)
			d.View["executionPlan"] = encode(executionPlan{Version: 1, Requirements: []executionRequirement{
				{ID: "code", Criterion: "READMEがある", Owner: "implementer", Method: "確認", Expected: "存在", EvidenceKind: "fixed_test"},
				{ID: "external", Criterion: "READMEを確認", Owner: "controller", Method: "確認", Expected: "成功", EvidenceKind: "external_check"},
			}})
			d.View["executionReceipts"] = encode([]map[string]any{{"requirement": "external", "generation": d.Generation, "recordID": "receipt-1", "planSHA": sha, "head": head, "status": "passed", "source": "controller", "detail": "対象版の確認済み"}})
			f.Job.Raw = encode(d)
			f.CurrentView = d.View
			patches := 0
			f.GiteaOverride = func(w http.ResponseWriter, r *http.Request) bool {
				if variant == "revoked-during-close" && r.URL.Path == "/api/v1/repos/owner/project/issues/7/timeline" {
					delete(f.CurrentView, "executionReceipts")
				}
				if r.Method == "PATCH" && r.URL.Path == "/api/v1/repos/owner/project/issues/7" {
					patches++
					fmt.Fprint(w, `{"state":"closed"}`)
					return true
				}
				return false
			}
			original := f.Executor.Call
			f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
				a, err := original(ctx, req)
				if !req.Review {
					if err := os.Remove(filepath.Join(req.Policy.Tree, "feature.txt")); err != nil {
						t.Fatal(err)
					}
					return a, err
				}
				var v map[string]any
				if err := json.Unmarshal(a.JSON, &v); err != nil {
					t.Fatal(err)
				}
				v["acceptanceEvidence"] = []acceptanceEvidence{{Criterion: "code", Evidence: "README.md:1"}, {Criterion: "external", Evidence: "README.md:1"}}
				a.JSON = encode(v)
				if variant == "receipt-revoked" {
					delete(f.CurrentView, "executionReceipts")
				} else if variant == "plan-changed" {
					f.CurrentView["executionPlanSHA"] = encode(strings.Repeat("b", 64))
				}
				return a, err
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil || (variant == "unchanged" && (state.Status != "merged" || patches != 1)) || (variant != "unchanged" && (state.Status != "held" || patches != 0)) {
				t.Fatalf("status=%s patches=%d err=%v", state.Status, patches, err)
			}
		})
	}
}

func TestNoDiffCloseRejectsIssueUpdatedAfterReview(t *testing.T) {
	f := newPipeline(t, "approve")
	f.Executor.Config.Repositories[0].TestCommand = fixtureShellCommand(f, "true")
	updated, patches := false, 0
	f.GiteaOverride = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/repos/owner/project/issues/7" {
			return false
		}
		if r.Method == "PATCH" {
			patches++
			fmt.Fprint(w, `{"state":"closed"}`)
			return true
		}
		body := "受入条件: README.mdがある"
		if updated {
			body = "受入条件: 新しい機能がある"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"number": 7, "title": "Implement feature", "body": body, "state": "open", "user": map[string]string{"login": "issue-desk-intake"}})
		return true
	}
	original := f.Executor.Call
	f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
		a, err := original(ctx, req)
		if !req.Review {
			if err := os.Remove(filepath.Join(req.Policy.Tree, "feature.txt")); err != nil {
				t.Fatal(err)
			}
			return a, err
		}
		var v map[string]any
		if err := json.Unmarshal(a.JSON, &v); err != nil {
			t.Fatal(err)
		}
		v["acceptanceEvidence"] = []acceptanceEvidence{{Criterion: "README.mdがある", Evidence: "README.md:1"}}
		a.JSON = encode(v)
		updated = true
		return a, err
	}
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil || state.Status != "held" || patches != 0 {
		t.Fatalf("status=%s patches=%d err=%v", state.Status, patches, err)
	}
}

func TestNoDiffCloseRejectsIgnoredFileEvidence(t *testing.T) {
	f := newPipeline(t, "approve")
	f.AllowUsage = true
	f.Executor.Config.Repositories[0].TestCommand = fixtureShellCommand(f, "true")
	f.Executor.Config.Repositories[0].AutoMerge = false
	source := filepath.Join(f.root, "source")
	if err := os.WriteFile(filepath.Join(source, ".gitignore"), []byte("feature.txt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.git(source, "add", ".gitignore")
	f.git(source, "commit", "-m", "ignore local feature")
	f.git(source, "push", f.bare, "main")
	patches, implementations := 0, 0
	f.GiteaOverride = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "PATCH" && r.URL.Path == "/api/v1/repos/owner/project/issues/7" {
			patches++
			fmt.Fprint(w, `{"state":"closed"}`)
			return true
		}
		return false
	}
	original := f.Executor.Call
	f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
		a, err := original(ctx, req)
		if !req.Review {
			implementations++
			if implementations > 1 {
				if err := os.WriteFile(filepath.Join(req.Policy.Tree, "revision.txt"), []byte("fixed\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			return a, err
		}
		var v map[string]any
		if err := json.Unmarshal(a.JSON, &v); err != nil {
			t.Fatal(err)
		}
		v["acceptanceEvidence"] = []acceptanceEvidence{{Criterion: "feature.txtを生成する", Evidence: "feature.txt:1"}}
		a.JSON = encode(v)
		return a, err
	}
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil || patches != 0 || implementations < 2 || state.Status == "merged" {
		t.Fatalf("status=%s patches=%d implementations=%d err=%v", state.Status, patches, implementations, err)
	}
}

func TestNoDiffCloseReopenedIssueDoesNotReplayMerged(t *testing.T) {
	f := newPipeline(t, "approve")
	f.AllowUsage = true
	f.Executor.Config.Repositories[0].TestCommand = fixtureShellCommand(f, "true")
	patches, implementations := 0, 0
	f.GiteaOverride = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/repos/owner/project/issues/7" {
			return false
		}
		if r.Method == "PATCH" {
			patches++
			fmt.Fprint(w, `{"state":"closed"}`)
			return true
		}
		fmt.Fprint(w, `{"number":7,"title":"Implement feature","body":"受入条件: README.mdがある","state":"open","user":{"login":"issue-desk-intake"}}`)
		return true
	}
	original := f.Executor.Call
	f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
		a, err := original(ctx, req)
		if !req.Review {
			implementations++
			if implementations == 1 {
				if err := os.Remove(filepath.Join(req.Policy.Tree, "feature.txt")); err != nil {
					t.Fatal(err)
				}
			}
			return a, err
		}
		var v map[string]any
		if err := json.Unmarshal(a.JSON, &v); err != nil {
			t.Fatal(err)
		}
		v["acceptanceEvidence"] = []acceptanceEvidence{{Criterion: "README.mdがある", Evidence: "README.md:1"}}
		a.JSON = encode(v)
		return a, err
	}
	fence := func(context.Context) error { return nil }
	first, err := f.Executor.Execute(context.Background(), f.Job, fence)
	if err != nil || first.Status != "merged" || patches != 1 {
		t.Fatalf("first=%s patches=%d err=%v", first.Status, patches, err)
	}
	second, err := f.Executor.Execute(context.Background(), f.Job, fence)
	if err != nil || implementations != 2 || patches != 1 || f.CreatePosts != 1 {
		t.Fatalf("second=%s implementations=%d patches=%d prs=%d err=%v", second.Status, implementations, patches, f.CreatePosts, err)
	}
}
