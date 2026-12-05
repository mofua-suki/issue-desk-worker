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
	"time"

	"issue-desk-worker/internal/gitea"
	"issue-desk-worker/internal/gitwork"
)

// directMergeRequest は、マージ依頼できる直接PRのブランチと依頼を用意する。
func directMergeRequest(t *testing.T, f *pipelineFixture, id string) *requestProgress {
	t.Helper()
	source := filepath.Join(f.root, "source")
	f.Branch = "chat/direct"
	f.git(source, "checkout", "-b", f.Branch)
	if err := os.WriteFile(filepath.Join(source, "feature.txt"), []byte("accepted feature\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.git(source, "add", "feature.txt")
	f.git(source, "commit", "-m", "feature")
	f.git(source, "push", f.bare, f.Branch)
	f.head = f.git(source, "rev-parse", "HEAD")
	f.pull = true
	return &requestProgress{Request: monitorRequest{ID: id, Kind: "merge_manual", Repo: "owner/project", Payload: encode(map[string]any{"number": 1, "head": f.head})}, Stage: "claimed"}
}

func giteaRefusal(t *testing.T, message string) string {
	t.Helper()
	body, err := json.Marshal(map[string]string{"message": message, "url": "http://gitea/api/swagger"})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestMergeRefusalKeepsGiteaReason(t *testing.T) {
	f := newPipeline(t, "approve")
	p := directMergeRequest(t, f, "126-aabbccdd")
	f.MergeFailStatus = 405
	f.MergeFailBody = giteaRefusal(t, "The PR cannot be fast-forwarded")
	result, err := f.Executor.mergeRequestedPull(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	message, _ := result["message"].(string)
	if result["status"] != "failed" || f.merged {
		t.Fatalf("result %v", result)
	}
	for _, want := range []string{"マージ後のPRの結果を確認できません", "405", "The PR cannot be fast-forwarded"} {
		if !strings.Contains(message, want) {
			t.Fatalf("%q がありません: %s", want, message)
		}
	}
}

func TestMergeRefusalWithoutJSONKeepsBody(t *testing.T) {
	f := newPipeline(t, "approve")
	p := directMergeRequest(t, f, "127-aabbccdd")
	f.MergeFailStatus = 502
	f.MergeFailBody = "bad gateway from proxy"
	result, err := f.Executor.mergeRequestedPull(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if message, _ := result["message"].(string); result["status"] != "failed" || !strings.Contains(message, "bad gateway from proxy") {
		t.Fatalf("result %v", result)
	}
}

func TestMergeRefusalRedactsCredentialsAndLimitsLength(t *testing.T) {
	f := newPipeline(t, "approve")
	p := directMergeRequest(t, f, "128-aabbccdd")
	f.Executor.secret = "fixture-gitea-credential"
	// 秘密の検査に掛からないよう、トークン様の値は実行時に組み立てる。
	token := "idk_" + strings.Repeat("a", 24)
	f.MergeFailStatus = 405
	f.MergeFailBody = giteaRefusal(t, "denied "+f.Executor.secret+" "+token+" "+strings.Repeat("x", 5000))
	result, err := f.Executor.mergeRequestedPull(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	message, _ := result["message"].(string)
	if result["status"] != "failed" || !strings.Contains(message, "denied [REDACTED] [REDACTED]") {
		t.Fatalf("result %v", result)
	}
	if strings.Contains(message, f.Executor.secret) || strings.Contains(message, token) {
		t.Fatalf("資格情報が残っています: %s", message)
	}
	// 理由は上限で切り、観測した状態(merged・open・mergeable)の文は別に添える。
	if limit := len([]rune("マージ後のPRの結果を確認できません(観測: merged=false, open=true, mergeable=true): ")) + mergeErrorLimit; len([]rune(message)) > limit {
		t.Fatalf("長すぎます: %d", len([]rune(message)))
	}
	saved, err := f.Executor.loadRequest(p.Request)
	if err != nil || strings.Contains(saved.MergeError, f.Executor.secret) || strings.Contains(saved.MergeError, token) {
		t.Fatalf("保存した理由が伏せられていません: %v %s", err, saved.MergeError)
	}
}

func TestMergeErrorWithConfirmedMergeIsMerged(t *testing.T) {
	f := newPipeline(t, "approve")
	p := directMergeRequest(t, f, "129-aabbccdd")
	f.MergeFailStatus = 500
	f.MergeFailApplied = true
	f.MergeFailBody = giteaRefusal(t, "response lost")
	result, err := f.Executor.mergeRequestedPull(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if result["status"] != "merged" || result["mergeCommit"] != f.head || !f.merged {
		t.Fatalf("result %v", result)
	}
}

func TestMergeReasonSurvivesFailedRereadAndResume(t *testing.T) {
	f := newPipeline(t, "approve")
	p := directMergeRequest(t, f, "130-aabbccdd")
	f.MergeFailStatus = 405
	f.MergeFailBody = giteaRefusal(t, "The PR cannot be fast-forwarded")
	f.PullFailAfterPost = 500
	result, err := f.Executor.mergeRequestedPull(context.Background(), p)
	if err == nil || result != nil {
		t.Fatalf("読み直しの失敗を返していません: %v %v", result, err)
	}
	if !strings.Contains(err.Error(), "The PR cannot be fast-forwarded") {
		t.Fatalf("エラーに理由がありません: %v", err)
	}
	saved, err := f.Executor.loadRequest(p.Request)
	if err != nil || saved.Stage != "posted" {
		t.Fatalf("再開の印がありません: %v", err)
	}
	f.PullFailAfterPost = 0
	resumed, err := f.Executor.mergeRequestedPull(context.Background(), saved)
	if err != nil {
		t.Fatal(err)
	}
	message, _ := resumed["message"].(string)
	if resumed["status"] != "failed" || !strings.Contains(message, "指定headのfast-forwardマージを確認できません") || !strings.Contains(message, "The PR cannot be fast-forwarded") {
		t.Fatalf("result %v", resumed)
	}
	if f.MergePosts != 1 {
		t.Fatalf("マージ要求を再送しました: %d", f.MergePosts)
	}
}

func TestResumeWithoutMergeErrorKeepsFixedMessage(t *testing.T) {
	f := newPipeline(t, "approve")
	p := directMergeRequest(t, f, "131-aabbccdd")
	p.Stage = "posted"
	p.Branch = f.Branch
	p.Base = "main"
	result, err := f.Executor.mergeRequestedPull(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if result["status"] != "failed" || result["message"] != "指定headのfast-forwardマージを確認できません(観測: merged=false, open=true, mergeable=true)" || f.MergePosts != 0 {
		t.Fatalf("result %v", result)
	}
}

func TestResumeMergeVerifiesDescendantCommit(t *testing.T) {
	for _, tc := range []struct {
		name, status            string
		unrelated, deleteBranch bool
	}{
		{name: "descendant", status: "merged"},
		{name: "deleted branch", status: "merged", deleteBranch: true},
		{name: "unrelated", status: "failed", unrelated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPipeline(t, "approve")
			p := directMergeRequest(t, f, "132-aabbccdd")
			f.PullFailAfterPost = 500
			if result, err := f.Executor.mergeRequestedPull(context.Background(), p); err == nil || result != nil || f.MergePosts != 1 {
				t.Fatalf("first result=%v err=%v posts=%d", result, err, f.MergePosts)
			}
			saved, err := f.Executor.loadRequest(p.Request)
			if err != nil || saved.Stage != "posted" {
				t.Fatalf("saved=%v err=%v", saved, err)
			}
			source := filepath.Join(f.root, "source")
			if tc.unrelated {
				f.git(source, "checkout", "--detach", f.head+"^")
			}
			f.git(source, "commit", "--allow-empty", "-m", "observed merge commit")
			f.MergeCommit = f.git(source, "rev-parse", "HEAD")
			f.git(source, "push", "--force", f.bare, "HEAD:refs/heads/main")
			if tc.deleteBranch {
				f.git(f.root, "--git-dir", f.bare, "update-ref", "-d", "refs/heads/"+f.Branch)
				f.pull = false // The API retains the PR head after branch deletion.
			}
			f.PullFailAfterPost = 0
			result, err := f.Executor.mergeRequestedPull(context.Background(), saved)
			if err != nil || result["status"] != tc.status || f.MergePosts != 1 {
				t.Fatalf("result=%v err=%v posts=%d", result, err, f.MergePosts)
			}
			if tc.unrelated && !strings.Contains(result["message"].(string), "マージ結果未確認") {
				t.Fatalf("result=%v", result)
			}
		})
	}
}

func TestMergeAncestryFetchFailureKeepsPostedForResume(t *testing.T) {
	f := newPipeline(t, "approve")
	p := directMergeRequest(t, f, "133-aabbccdd")
	source := filepath.Join(f.root, "source")
	f.git(source, "commit", "--allow-empty", "-m", "observed merge commit")
	f.MergeCommit = f.git(source, "rev-parse", "HEAD")
	f.git(source, "push", f.bare, "HEAD:refs/heads/observed-merge")

	marker := filepath.Join(f.root, "fail-fetch")
	script := filepath.Join(f.root, "git")
	body := fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
	if [ "$arg" = fetch ] && [ -f %q ]; then
		echo 'temporary fetch failure' >&2
		exit 128
	fi
done
exec %q "$@"
`, marker, f.Executor.Config.Git)
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	f.Executor.Config.Git = script
	f.MergeFailStatus = 500
	f.MergeFailApplied = true
	f.MergeFailBody = giteaRefusal(t, "response lost")
	f.PullOverride = func(pull *gitea.Pull) {
		if pull.Merged {
			if err := os.WriteFile(marker, nil, 0600); err != nil {
				t.Error(err)
			}
		}
	}

	ctx := context.Background()
	result, err := f.Executor.mergeRequestedPull(ctx, p)
	if err == nil || result != nil || !strings.Contains(err.Error(), "temporary fetch failure") || !strings.Contains(err.Error(), "response lost") || f.MergePosts != 1 {
		t.Fatalf("first result=%v err=%v posts=%d", result, err, f.MergePosts)
	}
	saved, err := f.Executor.loadRequest(p.Request)
	if err != nil || saved.Stage != "posted" {
		t.Fatalf("saved=%v err=%v", saved, err)
	}
	f.PullOverride = nil
	result, err = f.Executor.mergeRequestedPull(ctx, saved)
	if err == nil || result != nil || !strings.Contains(err.Error(), "temporary fetch failure") || !strings.Contains(err.Error(), "response lost") || f.MergePosts != 1 {
		t.Fatalf("retry result=%v err=%v posts=%d", result, err, f.MergePosts)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	result, err = f.Executor.mergeRequestedPull(ctx, saved)
	if err != nil || result["status"] != "merged" || result["mergeCommit"] != f.MergeCommit || f.MergePosts != 1 {
		t.Fatalf("resumed result=%v err=%v posts=%d", result, err, f.MergePosts)
	}
}

func TestProtectedMergeNeedsDelegatedApproval(t *testing.T) {
	for name, extra := range map[string]map[string]any{
		"承認なし":    {},
		"印なし":     {"approval": "PR 1 の権限変更をマージして"},
		"印だけ":     {"approvalDelegated": true},
		"番号違いの発言": {"approval": "PR 99 の権限変更をマージして", "approvalDelegated": true},
	} {
		f := newPipeline(t, "approve")
		p := directMergeRequest(t, f, "130-aabbccdd")
		f.Executor.Config.Fleet.ReleasePolicy.PermissionFiles = []string{"feature.txt"}
		var payload map[string]any
		if err := json.Unmarshal(p.Request.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		for key, value := range extra {
			payload[key] = value
		}
		p.Request.Payload = encode(payload)
		result, err := f.Executor.mergeRequestedPull(context.Background(), p)
		if err != nil {
			t.Fatal(name, err)
		}
		if result["status"] != "refused" || f.merged {
			t.Fatalf("%s: %v", name, result)
		}
	}
}

func TestManualMergeTransient(t *testing.T) {
	for _, tc := range []struct {
		name   string
		count  int
		status string
		posts  int
	}{{"recovers", 1, "merged", 2}, {"bounded", 0, "failed", 60}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPipeline(t, "approve")
			p := directMergeRequest(t, f, "134-aabbccdd")
			head := f.head
			f.MergeFailStatus, f.MergeFailCount = 405, tc.count
			f.MergeFailBody = giteaRefusal(t, "Please try again later")
			f.Executor.mergeRetryWait = func(context.Context, time.Duration) error { return nil }
			if tc.count == 1 {
				reads := 0
				f.PullOverride = func(pull *gitea.Pull) {
					if f.MergePosts == 1 {
						reads++
						if reads < 3 {
							pull.Mergeable = false
						}
					}
				}
			}
			result, err := f.Executor.mergeRequestedPull(context.Background(), p)
			if err != nil || result["status"] != tc.status || f.MergePosts != tc.posts {
				t.Fatalf("result=%v err=%v posts=%d", result, err, f.MergePosts)
			}
			if tc.status == "failed" && !strings.Contains(fmt.Sprint(result["message"]), "Please try again later") {
				t.Fatalf("result=%v", result)
			}
			for _, got := range f.MergeHeads {
				if got != head {
					t.Fatalf("head=%s want=%s", got, head)
				}
			}
		})
	}
}

func TestManualMergeTransientSafety(t *testing.T) {
	for _, name := range []string{"head", "closed", "base", "review", "turn", "cancel", "unreadable", "unreadable immediately"} {
		t.Run(name, func(t *testing.T) {
			f := newPipeline(t, "approve")
			p := directMergeRequest(t, f, "135-aabbccdd")
			f.MergeFailStatus = 405
			f.MergeFailBody = giteaRefusal(t, "Please try again later")
			if name == "unreadable immediately" {
				f.PullFailAfterPost = 500
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.Executor.mergeRetryWait = func(context.Context, time.Duration) error {
				switch name {
				case "head":
					f.PullOverride = func(p *gitea.Pull) { p.Head.SHA = strings.Repeat("a", 40) }
				case "closed":
					f.PullOverride = func(p *gitea.Pull) { p.State = "closed" }
				case "base":
					source := filepath.Join(f.root, "source")
					f.git(source, "checkout", "main")
					f.git(source, "commit", "--allow-empty", "-m", "base moved")
					f.git(source, "push", f.bare, "main")
				case "review":
					f.Reviews = []map[string]any{{"state": "REQUEST_CHANGES"}}
				case "turn":
					f.TurnRenewStatus = 409
				case "cancel":
					cancel()
				case "unreadable":
					f.PullFailAfterPost = 500
				}
				return nil
			}
			result, err := f.Executor.mergeRequestedPull(ctx, p)
			if f.MergePosts != 1 {
				t.Fatalf("result=%v err=%v posts=%d", result, err, f.MergePosts)
			}
			switch name {
			case "head", "closed", "review":
				if err != nil || result["status"] != "refused" {
					t.Fatalf("result=%v err=%v", result, err)
				}
			case "base":
				if err == nil || result != nil {
					t.Fatalf("result=%v err=%v", result, err)
				}
			default:
				if err == nil {
					t.Fatalf("result=%v err=%v", result, err)
				}
			}
		})
	}
}

// 同じ確定的な原因で結果を出せない失敗が3回続くと、依頼を理由付きの failed で終え、受付へ送る。
// 応答の本文が毎回変わっても同じ原因として数え、Gitの取得の拒否も数える。確定的でない失敗は数えない。
func TestManualMergePermanentFailureLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		override func(f *pipelineFixture, calls *int) func(http.ResponseWriter, *http.Request) bool
		want     string
		limited  bool
	}{
		{
			name: "PR取得の403（64KiBを超え、毎回変わる本文）",
			override: func(f *pipelineFixture, calls *int) func(http.ResponseWriter, *http.Request) bool {
				return func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method != http.MethodGet || r.URL.Path != "/api/v1/repos/owner/project/pulls/1" {
						return false
					}
					*calls++
					w.WriteHeader(403)
					fmt.Fprintf(w, `{"trace":"%d-%s","message":"forbidden %d"}`, *calls, strings.Repeat("x", 70<<10), *calls)
					return true
				}
			},
			want:    "HTTP 403",
			limited: true,
		},
		{
			name: "Gitのupload-packの403",
			override: func(f *pipelineFixture, calls *int) func(http.ResponseWriter, *http.Request) bool {
				return func(w http.ResponseWriter, r *http.Request) bool {
					if strings.HasPrefix(r.URL.Path, "/api/") || !strings.Contains(r.URL.RawQuery+r.URL.Path, "git-upload-pack") {
						return false
					}
					*calls++
					w.WriteHeader(403)
					return true
				}
			},
			want:    "認証・権限で拒否されました",
			limited: true,
		},
		{
			name: "PR取得の503は数えない",
			override: func(f *pipelineFixture, calls *int) func(http.ResponseWriter, *http.Request) bool {
				return func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method != http.MethodGet || r.URL.Path != "/api/v1/repos/owner/project/pulls/1" {
						return false
					}
					*calls++
					w.WriteHeader(503)
					return true
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPipeline(t, "approve")
			p := directMergeRequest(t, f, "130-aabbccdd")
			f.NextRequest = &p.Request
			f.Executor.Config.Assignments.Implementers = map[string][]string{p.Request.Repo: {"fixture"}}
			calls := 0
			f.GiteaOverride = tc.override(f, &calls)
			for round := 1; round <= permanentFailureLimit+1; round++ {
				f.Executor.requestsNext = time.Time{}
				err := f.Executor.ProcessRequestsFor(context.Background(), []string{p.Request.Repo})
				saved, loadErr := f.Executor.loadRequest(p.Request)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				if !tc.limited {
					if err == nil || len(saved.Result) != 0 || saved.FailureCount != 0 || len(f.RequestPosts) != 0 {
						t.Fatalf("round %d: 確定的でない失敗を数えました: err=%v saved=%+v posts=%v", round, err, saved, f.RequestPosts)
					}
					continue
				}
				if round < permanentFailureLimit {
					if err == nil || len(saved.Result) != 0 || saved.FailureCount != round || !strings.Contains(saved.FailureCause, tc.want) || len(f.RequestPosts) != 0 {
						t.Fatalf("round %d: err=%v saved=%+v posts=%v", round, err, saved, f.RequestPosts)
					}
					continue
				}
				if round == permanentFailureLimit && err != nil {
					t.Fatalf("round %d: %v", round, err)
				}
				var result struct{ Status, Message string }
				if json.Unmarshal(saved.Result, &result) != nil || saved.Stage != "result" || result.Status != "failed" || !strings.Contains(result.Message, tc.want) || !strings.Contains(result.Message, "3回") {
					t.Fatalf("round %d: stage=%s result=%s", round, saved.Stage, saved.Result)
				}
				if strings.Contains(result.Message, "forbidden") || strings.Contains(result.Message, "xxxx") {
					t.Fatalf("応答の本文が理由に入りました: %s", result.Message)
				}
				if len(f.RequestResults) == 0 || string(f.RequestResults[len(f.RequestResults)-1]) != string(saved.Result) {
					t.Fatalf("受付へ送っていません: %s", f.RequestResults)
				}
				if f.MergePosts != 0 {
					t.Fatalf("マージを送りました: %d", f.MergePosts)
				}
			}
			if calls == 0 {
				t.Fatal("想定した失敗を起こしていません")
			}
		})
	}
}

// 確定的でない失敗（429・5xx・通信断・時間切れ・取消・Gitの通信障害）は原因にせず、回数を変えない。
func TestManualMergeTransientFailuresAreNotCounted(t *testing.T) {
	for name, err := range map[string]error{
		"429":        &gitea.Error{Status: 429, Call: "GET /repos/{owner}/{repo}/pulls/{index}"},
		"500":        &gitea.Error{Status: 500, Call: "GET /repos/{owner}/{repo}/pulls/{index}"},
		"502":        fmt.Errorf("PRを読めません: %w", &gitea.Error{Status: 502}),
		"通信断":        &gitea.UnreachableError{Call: "GET /repos/{owner}/{repo}/pulls/{index}", Kind: "connection reset"},
		"時間切れ":       fmt.Errorf("PRを読めません: %w", context.DeadlineExceeded),
		"取消":         context.Canceled,
		"Gitの名前解決失敗": &gitwork.GitCommandError{Subcommand: "fetch", Code: 128, Detail: "fatal: unable to access 'https://example.invalid/': Could not resolve host: example.invalid"},
		"Gitの時間切れ":   &gitwork.GitCommandError{Subcommand: "fetch", Code: 128, Detail: "fatal: unable to access: Operation timed out after 30000 milliseconds"},
	} {
		if cause := permanentCause(err); cause != "" {
			t.Errorf("%s: 確定的な原因として数えました: %s", name, cause)
		}
	}
}

// 制御用ミラーの失敗（復元不能・特定不能・段つき）は原因が空で、直接マージ依頼が3回で failed にならない。
func TestManualMergeMirrorFailureIsNotCounted(t *testing.T) {
	staged := &gitwork.MirrorFailure{Stage: "修復後のfsck", Tail: "error: broken", Err: gitwork.ErrMirrorCorrupt}
	unidentified := &gitwork.MirrorFailure{Stage: "破損箇所の特定", Err: gitwork.ErrMirrorUnidentified}
	for name, mirrorErr := range map[string]error{
		"復元不能":    gitwork.ErrMirrorCorrupt,
		"段つき復元不能": fmt.Errorf("作業ツリーを開けません: %w", staged),
		"特定不能":    unidentified,
	} {
		t.Run(name, func(t *testing.T) {
			if cause := permanentCause(mirrorErr); cause != "" {
				t.Fatalf("確定的な原因として数えました: %s", cause)
			}
			f := newPipeline(t, "approve")
			p := directMergeRequest(t, f, "132-aabbccdd")
			if err := f.Executor.saveRequest(p); err != nil {
				t.Fatal(err)
			}
			for round := 1; round <= permanentFailureLimit+1; round++ {
				result, err := f.Executor.recordRequestFailure(p, mirrorErr)
				if err != nil || result != nil {
					t.Fatalf("round %d: failed にしました: result=%v err=%v", round, result, err)
				}
			}
			saved, err := f.Executor.loadRequest(p.Request)
			if err != nil {
				t.Fatal(err)
			}
			if saved.FailureCount != 0 || saved.FailureCause != "" || saved.Stage == "result" {
				t.Fatalf("失敗を数えました: %+v", saved)
			}
		})
	}
}

// マージを送った後（posted）の失敗は結果不明なので、確定的な拒否でも数えず、failed にしない。
func TestManualMergePostedFailureIsNotCounted(t *testing.T) {
	f := newPipeline(t, "approve")
	p := directMergeRequest(t, f, "131-aabbccdd")
	p.Stage = "posted"
	if err := f.Executor.saveRequest(p); err != nil {
		t.Fatal(err)
	}
	refused := &gitea.Error{Status: 403, Call: "GET /repos/{owner}/{repo}/pulls/{index}"}
	for round := 1; round <= permanentFailureLimit+1; round++ {
		result, err := f.Executor.recordRequestFailure(p, refused)
		if err != nil || result != nil {
			t.Fatalf("round %d: 送信後の失敗を数えました: result=%v err=%v", round, result, err)
		}
	}
	saved, err := f.Executor.loadRequest(p.Request)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Stage != "posted" || saved.FailureCount != 0 || saved.FailureCause != "" {
		t.Fatalf("送信後の記録を変えました: %+v", saved)
	}
}
