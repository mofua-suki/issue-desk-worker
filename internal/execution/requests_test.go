package execution

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"issue-desk-worker/internal/gitea"
	"issue-desk-worker/internal/intake"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func createRequestedPullForTest(ctx context.Context, e *Executor, r monitorRequest) (map[string]any, error) {
	progress, err := e.loadRequest(r)
	if err != nil {
		return nil, err
	}
	return e.createRequestedPullProgress(ctx, progress)
}

type closeFixture struct {
	branch, repo, state, issueState string
	merged                          bool
	closes, comments                int
	resultPosts                     []json.RawMessage
	failDelivery                    bool
	next                            *monitorRequest
}

func (f *closeFixture) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/v1/requests/next":
		json.NewEncoder(w).Encode(map[string]any{"request": f.next})
	case r.URL.Path == "/api/v1/user":
		fmt.Fprint(w, `{"id":1}`)
	case strings.HasSuffix(r.URL.Path, "/comments") && r.Method == "GET":
		fmt.Fprint(w, `[]`)
	case strings.HasSuffix(r.URL.Path, "/comments") && r.Method == "POST":
		f.comments++
		fmt.Fprint(w, `{}`)
	case strings.HasSuffix(r.URL.Path, "/issues/7"):
		json.NewEncoder(w).Encode(map[string]any{"state": f.issueState})
	case strings.HasSuffix(r.URL.Path, "/pulls/1") && r.Method == "GET":
		json.NewEncoder(w).Encode(map[string]any{"state": f.state, "merged": f.merged, "head": map[string]any{"ref": f.branch, "repo": map[string]string{"full_name": f.repo}}})
	case strings.HasSuffix(r.URL.Path, "/pulls/1") && r.Method == "PATCH":
		f.closes++
		f.state = "closed"
		fmt.Fprint(w, `{"state":"closed"}`)
	case strings.HasSuffix(r.URL.Path, "/result"):
		var body struct {
			Result json.RawMessage `json:"result"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad result", 400)
			return
		}
		f.resultPosts = append(f.resultPosts, body.Result)
		if f.failDelivery {
			w.WriteHeader(503)
			return
		}
		fmt.Fprint(w, `{}`)
	default:
		http.Error(w, "unexpected request", 404)
	}
}

func closeExecutor(t *testing.T, f *closeFixture) *Executor {
	t.Helper()
	s := httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(s.Close)
	gs := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(gs.Close)
	g, err := gitea.New(gs.URL, "fixture-token")
	if err != nil {
		t.Fatal(err)
	}
	api, err := intake.New(configBootstrap(s.URL), "idk_"+strings.Repeat("a", 43), s.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	e := &Executor{Gitea: g, API: api}
	e.Config.RuntimeDir = t.TempDir()
	return e
}

func TestDirectPRClose(t *testing.T) {
	for _, tc := range []struct {
		name, branch, repo, state, want string
		merged                          bool
		closes                          int
	}{
		{"open", "chat/request", "owner/project", "open", "closed", false, 1},
		{"branch", "other/request", "owner/project", "open", "refused", false, 0},
		{"empty branch", "chat/", "owner/project", "open", "refused", false, 0},
		{"fork", "chat/request", "other/project", "open", "refused", false, 0},
		{"invalid state", "chat/request", "owner/project", "unknown", "refused", false, 0},
		{"merged", "chat/request", "owner/project", "closed", "refused", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &closeFixture{branch: tc.branch, repo: tc.repo, state: tc.state, merged: tc.merged}
			e := closeExecutor(t, f)
			r := monitorRequest{ID: "200-aabbccdd", Repo: "owner/project", Payload: encode(map[string]any{"number": 1})}
			result, err := e.closeRequestedPull(context.Background(), r)
			if err != nil || result["status"] != tc.want || f.closes != tc.closes || f.comments != 0 || (tc.want == "refused" && result["message"] == "") {
				t.Fatalf("result=%v err=%v closes=%d comments=%d", result, err, f.closes, f.comments)
			}
		})
	}
}

func TestIssuePRClose(t *testing.T) {
	for _, tc := range []struct {
		name, branch, issueState, want string
		issue                          any
		closes, comments               int
	}{
		{"missing issue", "codex/issue-7-task", "closed", "refused", nil, 0, 0},
		{"valid", "codex/issue-7-task", "closed", "closed", 7, 1, 1},
		{"wrong branch", "codex/issue-8-task", "closed", "refused", 7, 0, 1},
		{"open issue", "codex/issue-7-task", "open", "refused", 7, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &closeFixture{branch: tc.branch, repo: "owner/project", state: "open", issueState: tc.issueState}
			e := closeExecutor(t, f)
			payload := map[string]any{"number": 1}
			if tc.issue != nil {
				payload["issue"] = tc.issue
			}
			result, err := e.closeRequestedPull(context.Background(), monitorRequest{ID: "201-aabbccdd", Repo: "owner/project", Payload: encode(payload)})
			if err != nil || result["status"] != tc.want || f.closes != tc.closes || f.comments != tc.comments {
				t.Fatalf("result=%v err=%v closes=%d comments=%d", result, err, f.closes, f.comments)
			}
		})
	}
}

func TestDirectPRCloseReplay(t *testing.T) {
	f := &closeFixture{branch: "chat/request", repo: "owner/project", state: "open"}
	e := closeExecutor(t, f)
	r := monitorRequest{ID: "202-aabbccdd", Kind: "pr_close", Repo: "owner/project", Payload: encode(map[string]any{"number": 1})}
	p, err := e.loadRequest(r)
	if err != nil {
		t.Fatal(err)
	}
	first, err := e.closeRequestedPull(context.Background(), p.Request)
	if err != nil || first["status"] != "closed" || f.closes != 1 {
		t.Fatalf("first=%v err=%v closes=%d", first, err, f.closes)
	}
	// Simulate interruption after the remote close but before result persistence.
	p, err = e.loadRequest(r)
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.closeRequestedPull(context.Background(), p.Request)
	if err != nil || second["status"] != "already_closed" || f.closes != 1 {
		t.Fatalf("second=%v err=%v closes=%d", second, err, f.closes)
	}
	if err := e.saveRequestResult(p, second, nil); err != nil {
		t.Fatal(err)
	}
	f.next = &r
	e.Config.Host = "fixture"
	e.Config.Repositories = []Repository{{Name: r.Repo}}
	e.Config.Assignments.Implementers = map[string][]string{r.Repo: {"fixture"}}
	f.failDelivery = true
	if err := e.processRequests(context.Background(), []string{r.Repo}, []string{"pr_close"}, false, nil); err == nil {
		t.Fatal("delivery should fail")
	}
	f.failDelivery = false
	e.requestsNext = time.Time{}
	if err := e.processRequests(context.Background(), []string{r.Repo}, []string{"pr_close"}, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.resultPosts) != 2 || string(f.resultPosts[0]) != string(f.resultPosts[1]) || f.closes != 1 || f.comments != 0 {
		t.Fatalf("posts=%s closes=%d comments=%d", f.resultPosts, f.closes, f.comments)
	}
}

func TestRequestedPatchPublishesExactContentAndResumesWithoutDuplicate(t *testing.T) {
	f := newPipeline(t, "approve")
	base := f.git(f.root, "--git-dir", f.bare, "rev-parse", "main")
	patch := "diff --git a/feature.txt b/feature.txt\nnew file mode 100644\nindex 0000000..0000000\n--- /dev/null\n+++ b/feature.txt\n@@ -0,0 +1 @@\n+accepted feature\n"
	sum := sha256.Sum256([]byte(patch))
	r := monitorRequest{ID: "123-aabbccdd", Kind: "pr_create", Repo: "owner/project"}
	p := prPayload{Title: "feature", Body: "feature body", Patch: patch, Base: base, PatchHash: hex.EncodeToString(sum[:])}
	r.Payload = encode(p)
	first, err := createRequestedPullForTest(context.Background(), f.Executor, r)
	if err != nil {
		t.Fatal(err)
	}
	if first["status"] != "created" {
		t.Fatalf("result %v", first)
	}
	before := f.git(f.root, "--git-dir", f.bare, "rev-parse", "chat/"+r.ID)
	second, err := createRequestedPullForTest(context.Background(), f.Executor, r)
	if err != nil {
		t.Fatal(err)
	}
	if second["number"] != first["number"] {
		t.Fatal("duplicate pull")
	}
	if after := f.git(f.root, "--git-dir", f.bare, "rev-parse", "chat/"+r.ID); after != before {
		t.Fatal("published branch changed")
	}
	if main := f.git(f.root, "--git-dir", f.bare, "rev-parse", "main"); main != base {
		t.Fatal("PR creation changed main")
	}
	content := f.git(f.root, "--git-dir", f.bare, "show", before+":feature.txt")
	if content != "accepted feature" {
		t.Fatal("patch content mismatch")
	}
}
func TestManualRequestTestsExactHeadAndStoresBeforeMerge(t *testing.T) {
	f := newPipeline(t, "approve")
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
	p := &requestProgress{Request: monitorRequest{ID: "124-aabbccdd", Kind: "merge_manual", Repo: "owner/project", Payload: encode(map[string]any{"number": 1, "head": f.head})}, Stage: "claimed"}
	result, err := f.Executor.mergeRequestedPull(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if result["status"] != "merged" || !f.merged {
		t.Fatalf("result %v", result)
	}
	if p.Stage != "posted" {
		t.Fatal("merge not persisted before sending")
	}
	saved, err := f.Executor.loadRequest(p.Request)
	if err != nil || saved.Stage != "posted" {
		t.Fatal("missing durable merge marker", err)
	}
	resumed, err := f.Executor.mergeRequestedPull(context.Background(), saved)
	if err != nil || resumed["status"] != "merged" {
		t.Fatal("resume failed", err, resumed)
	}
}

func TestManualMergeClaimedCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, stage, want string
		unassigned        bool
	}{
		{name: "claimed", stage: "claimed", want: "cancelled"},
		{name: "posted", stage: "posted", want: "merged"},
		{name: "saved result", stage: "result", want: "failed"},
		{name: "missing progress"},
		{name: "different payload", stage: "claimed"},
		{name: "reassigned", stage: "claimed", want: "cancelled", unassigned: true},
		{name: "reassigned posted", stage: "posted", want: "merged", unassigned: true},
		{name: "posted without saved base", stage: "posted", unassigned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const repo = "owner/project"
			const head = "1111111111111111111111111111111111111111"
			request := monitorRequest{ID: "147-aabbccdd", Kind: "merge_manual", Repo: repo, Payload: encode(mergeRequestPayload{Number: 1, Head: head})}
			path := "/api/v1/requests/" + request.ID
			claimedBy, cancelledAt := "fixture", "2026-12-05T00:00:00Z"
			merged, failPull, failDelivery := false, false, tc.stage == "result"
			observedHead, mergeCommit := head, head
			var posts []json.RawMessage
			var pulls, merges, lookups int
			serve := func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && (r.URL.Path == "/api/v1/requests/next" || r.URL.Path == path):
					if r.URL.Path == path {
						lookups++
						if !tc.unassigned {
							t.Error("担当内の依頼をIDで照会しました")
						}
					} else if tc.unassigned || r.URL.Query().Get("repo") != repo {
						t.Errorf("担当外のnextを呼びました: %s", r.URL)
					} else if r.URL.Query().Get("kind") != "merge_manual" {
						fmt.Fprint(w, `{"request":null}`)
						return
					}
					current := receivedRequest{monitorRequest: request, CancelRequestedAt: cancelledAt, ClaimedBy: claimedBy}
					if tc.name == "different payload" {
						current.Payload = encode(mergeRequestPayload{Number: 2, Head: head})
					}
					fmt.Fprint(w, string(encode(map[string]any{"request": current, "resumed": true})))
				case r.Method == "GET" && r.URL.Path == "/api/v1/repos/"+repo+"/pulls/1":
					pulls++
					if failPull {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					pull := gitea.Pull{Number: 1, Merged: merged, State: "open", Mergeable: true}
					pull.Head.Ref, pull.Head.SHA, pull.Head.Repo.FullName = "chat/direct", observedHead, repo
					pull.Base.Ref, pull.Base.Repo.FullName = "main", repo
					if merged {
						pull.State, pull.MergeCommitSHA = "closed", mergeCommit
					}
					fmt.Fprint(w, string(encode(pull)))
				case r.Method == "POST" && r.URL.Path == path+"/result":
					var body struct {
						Result json.RawMessage `json:"result"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					posts = append(posts, body.Result)
					if failDelivery {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				case r.Method == "POST" && r.URL.Path == "/api/v1/repos/"+repo+"/pulls/1/merge":
					merges++
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("予期しない要求: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			}
			transport := turnTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				serve(w, r)
				return w.Result(), nil
			})
			oldTransport := http.DefaultTransport
			http.DefaultTransport = transport
			t.Cleanup(func() { http.DefaultTransport = oldTransport })
			api, err := intake.New(configBootstrap("https://intake.example"), "idk_"+strings.Repeat("a", 43), transport)
			if err != nil {
				t.Fatal(err)
			}
			g, err := gitea.New("https://gitea.example", "fixture-token")
			if err != nil {
				t.Fatal(err)
			}
			e := &Executor{API: api, Gitea: g}
			e.Config.RuntimeDir, e.Config.Host = t.TempDir(), "fixture"
			e.Config.Repositories = []Repository{{Name: repo}}
			if !tc.unassigned {
				e.Config.Assignments.Implementers = map[string][]string{repo: {"fixture"}}
			}
			progress := &requestProgress{Request: request, Stage: tc.stage, Branch: "chat/direct", Base: "main", Head: head}
			if tc.name == "posted without saved base" {
				progress.Base, merged = "", true
			}
			if tc.stage == "result" {
				progress.Result = json.RawMessage(`{"status":"failed","message":"保存済みの実結果","attempt":2}`)
			}
			if tc.stage != "" {
				if err := e.saveRequest(progress); err != nil {
					t.Fatal(err)
				}
			}
			run := func(wantError bool) {
				t.Helper()
				e.busyRequestsNext = time.Time{}
				if err := e.ProcessBusyRequestsFor(context.Background(), []string{repo}); (err != nil) != wantError {
					t.Fatalf("取消の処理: err=%v wantError=%t", err, wantError)
				}
			}
			checkPending := func() {
				t.Helper()
				saved, err := e.requests().Saved(request.ID)
				if len(posts) != 0 || err != nil || saved.Stage != tc.stage || len(saved.Result) != 0 || saved.FailureCount != 0 {
					t.Fatalf("保留中の記録=%+v err=%v posts=%s", saved, err, posts)
				}
			}
			switch tc.name {
			case "claimed":
				claimedBy = "another-worker"
				run(false)
				checkPending()
				claimedBy = "fixture"
			case "posted", "reassigned posted":
				run(false)
				checkPending()
				failPull = true
				run(true)
				checkPending()
				failPull, merged, mergeCommit = false, true, ""
				run(false)
				checkPending()
				mergeCommit, observedHead = head, strings.Repeat("2", 40)
				run(false)
				checkPending()
				observedHead = head
			case "saved result":
				run(true)
				failDelivery = false
			case "missing progress":
				run(false)
			case "reassigned":
				claimedBy = "another-worker"
				run(false)
				checkPending()
				claimedBy, cancelledAt = "fixture", ""
				run(false)
				checkPending()
				cancelledAt = "2026-12-05T00:00:00Z"
			}
			run(tc.name == "different payload" || tc.name == "posted without saved base")
			if merges != 0 {
				t.Fatalf("取消後にマージを%d件送りました", merges)
			}
			saved, err := e.requests().Saved(request.ID)
			if tc.stage == "" {
				if !errors.Is(err, os.ErrNotExist) || len(posts) != 0 || pulls != 0 {
					t.Fatalf("未記録の依頼を結果にしました: saved=%+v err=%v posts=%s pulls=%d", saved, err, posts, pulls)
				}
				return
			}
			if tc.want == "" {
				checkPending()
				if pulls != 0 {
					t.Fatalf("照合情報が揃わない依頼でPRを%d件取得しました", pulls)
				}
				return
			}
			wantPosts, wantPulls := 1, 0
			if tc.stage == "result" {
				wantPosts = 2
			}
			if tc.stage == "posted" {
				wantPulls = 5
			}
			wantLookups := 0
			if tc.unassigned {
				wantLookups = 3
				if tc.stage == "posted" {
					wantLookups = wantPulls
				}
			}
			if err != nil || saved.Stage != "result" || len(posts) != wantPosts || pulls != wantPulls || lookups != wantLookups {
				t.Fatalf("saved=%+v err=%v posts=%s pulls=%d lookups=%d", saved, err, posts, pulls, lookups)
			}
			var result struct {
				Status      string `json:"status"`
				MergeCommit string `json:"mergeCommit"`
			}
			if err := json.Unmarshal(saved.Result, &result); err != nil || result.Status != tc.want || (tc.stage == "posted" && result.MergeCommit != head) {
				t.Fatalf("結果=%s err=%v", saved.Result, err)
			}
			if tc.stage == "result" && !bytes.Equal(saved.Result, progress.Result) {
				t.Fatalf("保存済み結果が変わりました: %s", saved.Result)
			}
			for _, post := range posts {
				if !bytes.Equal(post, saved.Result) {
					t.Fatalf("保存済み結果=%s 送信結果=%s", saved.Result, post)
				}
			}
		})
	}
}

func TestRowDeletionNeverReachesAutomaticMerge(t *testing.T) {
	f := newPipeline(t, "sql-delete")
	result, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "held" || result.HoldReason != "deletions" || f.merged {
		t.Fatalf("削除SQLが承認待ちを通過しました: %+v", result)
	}
}

func TestExistingJobWithoutProviderUsesConfiguredDefault(t *testing.T) {
	f := newPipeline(t, "approve")
	var d Descriptor
	if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
		t.Fatal(err)
	}
	d.Provider = ""
	f.Job.Raw = encode(d)
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil || state.Status != "merged" || !f.merged {
		t.Fatal("providerの無い旧ジョブが完了しません", err, state.Status)
	}
}

func TestPullCreateReturnsExistingOpenPullOfTheSameBranch(t *testing.T) {
	f := newPipeline(t, "approve")
	f.pull = true
	f.Branch = "fix/same-branch"
	f.Body = "別の依頼が作ったPR"
	f.head = "1111111111111111111111111111111111111111"
	r := monitorRequest{ID: "130-aabbccdd", Kind: "pr_create", Repo: "owner/project", Payload: encode(prPayload{Branch: "fix/same-branch", Title: "題", Body: "本文"})}
	result, err := createRequestedPullForTest(context.Background(), f.Executor, r)
	if err != nil || result["status"] != "created" || result["number"] != int64(1) || f.CreatePosts != 0 {
		t.Fatalf("既存PRを返すはずです: %v %v 作成=%d", result, err, f.CreatePosts)
	}
}

// 同じブランチから別の枝へ向いた開いているPRは、既定ブランチへのPR作成の結果にしない。
func TestPullCreateIgnoresOpenPullToAnotherBase(t *testing.T) {
	f := newPipeline(t, "approve")
	f.pull = true
	f.PullBase = "release"
	f.Branch = "fix/same-branch"
	f.Body = "別の枝へのPR"
	f.head = "1111111111111111111111111111111111111111"
	f.git(f.root, "--git-dir", f.bare, "branch", "fix/same-branch", "main")
	r := monitorRequest{ID: "132-aabbccdd", Kind: "pr_create", Repo: "owner/project", Payload: encode(prPayload{Branch: "fix/same-branch", Title: "題", Body: "本文"})}
	result, err := createRequestedPullForTest(context.Background(), f.Executor, r)
	if err != nil || f.CreatePosts != 1 || result["status"] != "created" || result["base"] != "main" {
		t.Fatalf("別の枝へのPRを結果にしました: %v 作成=%d %v", result, f.CreatePosts, err)
	}
}

func TestPullCreateRejectionBecomesRefusedInsteadOfRetryingForever(t *testing.T) {
	f := newPipeline(t, "approve")
	f.CreateStatus = 409
	r := monitorRequest{ID: "131-aabbccdd", Kind: "pr_create", Repo: "owner/project", Payload: encode(prPayload{Branch: "fix/other-branch", Title: "題", Body: "本文"})}
	f.git(f.root, "--git-dir", f.bare, "branch", "fix/other-branch", "main")
	for i := 0; i < 2; i++ {
		result, err := createRequestedPullForTest(context.Background(), f.Executor, r)
		if err != nil || result["status"] != "refused" {
			t.Fatalf("拒否は結果として終えるはずです: %v %v", result, err)
		}
	}
}

func TestBusyRequestsHandleBranchPRCreationAndReleasePatchOnes(t *testing.T) {
	f := newPipeline(t, "approve")
	f.Executor.Config.Host = "fixture"
	f.Executor.Config.Repositories = []Repository{{Name: "owner/project"}}
	f.Executor.Config.Assignments.Implementers = map[string][]string{"owner/project": {"fixture"}}
	f.git(f.root, "--git-dir", f.bare, "branch", "fix/busy", "main")
	f.NextRequest = &monitorRequest{ID: "140-aabbccdd", Kind: "pr_create", Repo: "owner/project", Payload: encode(prPayload{Branch: "fix/busy", Title: "題", Body: "本文"})}
	if err := f.Executor.ProcessBusyRequestsFor(context.Background(), []string{"owner/project"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.RequestKinds, []string{"merge_manual", "pr_create"}) || len(f.RequestPosts) != 1 || f.RequestPosts[0] != "/api/v1/requests/140-aabbccdd/result" || f.CreatePosts != 1 {
		t.Fatalf("ブランチ指定のPR作成を処理するはずです: kinds=%v posts=%v 作成=%d", f.RequestKinds, f.RequestPosts, f.CreatePosts)
	}
	f.Executor.busyRequestsNext = time.Time{}
	f.RequestPosts = nil
	f.NextRequest = &monitorRequest{ID: "141-aabbccdd", Kind: "pr_create", Repo: "owner/project", Payload: encode(prPayload{Title: "題", Body: "本文", Patch: "diff", Base: strings.Repeat("a", 40), PatchHash: "x"})}
	if err := f.Executor.ProcessBusyRequestsFor(context.Background(), []string{"owner/project"}); err != nil {
		t.Fatal(err)
	}
	if len(f.RequestPosts) != 1 || f.RequestPosts[0] != "/api/v1/requests/141-aabbccdd/release" || f.CreatePosts != 1 {
		t.Fatalf("パッチ指定は作業ツリーを使うので待ちへ戻すはずです: posts=%v 作成=%d", f.RequestPosts, f.CreatePosts)
	}
}

func TestBusyRequestsTakeManualMergeFirst(t *testing.T) {
	f := newPipeline(t, "approve")
	f.Executor.Config.Host = "fixture"
	f.Executor.Config.Repositories = []Repository{{Name: "owner/project"}}
	f.Executor.Config.Assignments.Implementers = map[string][]string{"owner/project": {"fixture"}}
	f.NextRequest = &monitorRequest{ID: "142-aabbccdd", Kind: "merge_manual", Repo: "owner/project", Payload: json.RawMessage(`{"number":0,"head":"x"}`)}
	if err := f.Executor.ProcessBusyRequestsFor(context.Background(), []string{"owner/project"}); err != nil {
		t.Fatal(err)
	}
	if len(f.RequestKinds) != 1 || f.RequestKinds[0] != "merge_manual" {
		t.Fatalf("手動マージを最初に引き取るはずです: %v", f.RequestKinds)
	}
	if len(f.RequestPosts) != 1 || f.RequestPosts[0] != "/api/v1/requests/142-aabbccdd/result" {
		t.Fatalf("ジョブ中でも待ちへ戻さず結果を返すはずです: %v", f.RequestPosts)
	}
}

// 公開済みの依頼の枝を後から誰かが進めていたら、手元のコミットが記録どおりでもPRを作らない。
func TestRequestedPatchRefusesPublishedBranchMovedByOthers(t *testing.T) {
	f := newPipeline(t, "approve")
	base := f.git(f.root, "--git-dir", f.bare, "rev-parse", "main")
	patch := "diff --git a/feature.txt b/feature.txt\nnew file mode 100644\nindex 0000000..0000000\n--- /dev/null\n+++ b/feature.txt\n@@ -0,0 +1 @@\n+accepted feature\n"
	sum := sha256.Sum256([]byte(patch))
	r := monitorRequest{ID: "124-aabbccdd", Kind: "pr_create", Repo: "owner/project"}
	r.Payload = encode(prPayload{Title: "feature", Body: "feature body", Patch: patch, Base: base, PatchHash: hex.EncodeToString(sum[:])})
	f.CreateStatus = 422
	if _, _ = createRequestedPullForTest(context.Background(), f.Executor, r); f.CreatePosts != 1 {
		t.Fatalf("PRの作成まで進んでいません: %d", f.CreatePosts)
	}
	// 第三者が公開済みの枝へ別のコミットを積む。
	published := f.git(f.root, "--git-dir", f.bare, "rev-parse", "chat/"+r.ID)
	tree := f.git(f.root, "--git-dir", f.bare, "rev-parse", published+"^{tree}")
	other := f.git(f.root, "--git-dir", f.bare, "-c", "user.name=x", "-c", "user.email=x@invalid", "commit-tree", "-p", published, "-m", "other", tree)
	f.git(f.root, "--git-dir", f.bare, "update-ref", "refs/heads/chat/"+r.ID, other)
	f.CreateStatus = 0
	posts := f.CreatePosts
	result, err := createRequestedPullForTest(context.Background(), f.Executor, r)
	if err == nil || !strings.Contains(err.Error(), "公開済みの依頼ブランチと記録が一致しません") || f.CreatePosts != posts {
		t.Fatalf("第三者が進めた枝でPRを作りました: %v %v", result, err)
	}
}

// パッチの依頼は、SHA256の不一致と、既定ブランチの祖先でないbaseを断る。
func TestRequestedPatchRefusesBadHashAndBase(t *testing.T) {
	f := newPipeline(t, "approve")
	main := f.git(f.root, "--git-dir", f.bare, "rev-parse", "main")
	patch := "diff --git a/feature.txt b/feature.txt\nnew file mode 100644\nindex 0000000..0000000\n--- /dev/null\n+++ b/feature.txt\n@@ -0,0 +1 @@\n+accepted feature\n"
	sum := sha256.Sum256([]byte(patch))
	tree := f.git(f.root, "--git-dir", f.bare, "rev-parse", main+"^{tree}")
	stray := f.git(f.root, "--git-dir", f.bare, "-c", "user.name=x", "-c", "user.email=x@invalid", "commit-tree", "-m", "stray", tree)
	f.git(f.root, "--git-dir", f.bare, "update-ref", "refs/heads/stray", stray)
	for _, tc := range []struct {
		id, want string
		p        prPayload
	}{
		{"125-aabbccdd", "パッチの内容・base・SHA256が不正です", prPayload{Title: "t", Body: "b", Patch: patch, Base: main, PatchHash: strings.Repeat("0", 64)}},
		{"126-aabbccdd", "baseが既定ブランチの祖先ではありません", prPayload{Title: "t", Body: "b", Patch: patch, Base: stray, PatchHash: hex.EncodeToString(sum[:])}},
	} {
		r := monitorRequest{ID: tc.id, Kind: "pr_create", Repo: "owner/project", Payload: encode(tc.p)}
		result, err := createRequestedPullForTest(context.Background(), f.Executor, r)
		if !strings.Contains(fmt.Sprint(err, result["message"]), tc.want) || f.CreatePosts != 0 {
			t.Fatalf("%s: 断っていません: %v %v", tc.want, result, err)
		}
	}
}

func newMergeRecoveryExecutor(t *testing.T, transport turnTransport) *Executor {
	t.Helper()
	api, err := intake.New(configBootstrap("https://intake.example"), "idk_"+strings.Repeat("a", 43), transport)
	if err != nil {
		t.Fatal(err)
	}
	e := &Executor{API: api}
	e.Config.RuntimeDir, e.Config.Host = t.TempDir(), "fixture"
	return e
}

func TestUnassignedMergeResultRecoveryAcrossCycles(t *testing.T) {
	const id = "148-aabbccdd"
	const route = "/api/v1/requests/" + id
	const cancelAt = "2026-12-05T00:00:00Z"
	request := monitorRequest{ID: id, Kind: "merge_manual", Repo: "owner/project", Payload: json.RawMessage(`{"number":1,"head":"1111111111111111111111111111111111111111"}`)}
	result := json.RawMessage(`{"status":"failed","message":"saved exact result","attempt":2}`)
	for _, mode := range []string{"accepted", "unconfirmed", "lost response accepted", "lost response unconfirmed", "post confirmation write failure", "done confirmation write failure"} {
		t.Run(mode, func(t *testing.T) {
			gets, posts := 0, 0
			done := mode == "accepted" || mode == "done confirmation write failure"
			e := newMergeRecoveryExecutor(t, func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch r.Method + " " + r.URL.Path {
				case "GET " + route:
					gets++
					current := receivedRequest{monitorRequest: request, Status: "claimed", ClaimedBy: "fixture", CancelRequestedAt: cancelAt}
					if done {
						current.Status = "done"
						current.Result = json.RawMessage(`{"attempt":2.0, "message":"saved exact \u0072esult", "status":"failed"}`)
						current.ClaimedBy, current.CancelRequestedAt = "", ""
					}
					json.NewEncoder(w).Encode(map[string]any{"request": current})
				case "POST " + route + "/result":
					posts++
					var body struct{ Result json.RawMessage }
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !bytes.Equal(body.Result, result) {
						t.Errorf("saved result changed: %s, err=%v", body.Result, err)
					}
					if posts == 1 && strings.HasPrefix(mode, "lost response") {
						done = mode == "lost response accepted"
						return nil, io.ErrUnexpectedEOF
					}
					done = true
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
				return w.Result(), nil
			})
			saved := &requestProgress{Request: request, Stage: "result", Result: result}
			if err := e.saveRequest(saved); err != nil {
				t.Fatal(err)
			}
			confirmation := e.mergeConfirmationFile(saved)
			if strings.HasSuffix(mode, "confirmation write failure") {
				if err := os.Mkdir(confirmation, 0700); err != nil {
					t.Fatal(err)
				}
			}
			firstFails := strings.HasPrefix(mode, "lost response") || strings.HasSuffix(mode, "confirmation write failure")
			if err := e.RecoverUnassignedMergeCancellations(context.Background()); (err != nil) != firstFails || (err != nil && !strings.Contains(err.Error(), id)) {
				t.Fatalf("first maintenance: %v", err)
			}
			if strings.HasSuffix(mode, "confirmation write failure") {
				if err := os.Remove(confirmation); err != nil {
					t.Fatal(err)
				}
			}
			wantGets, wantPosts := 1, 1
			if firstFails {
				wantGets = 2
			}
			switch mode {
			case "accepted", "done confirmation write failure":
				wantPosts = 0
			case "lost response unconfirmed":
				wantPosts = 2
			}
			// Recreate the executor to check that only a durable confirmation
			// suppresses the next GET, including after worker restart.
			for range 2 {
				cycle := &Executor{Config: e.Config, API: e.API}
				if err := cycle.RecoverUnassignedMergeCancellations(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if gets != wantGets || posts != wantPosts {
				t.Fatalf("GET=%d want %d, POST=%d want %d", gets, wantGets, posts, wantPosts)
			}
			p, err := e.requests().Saved(id)
			if err != nil || p.Stage != "result" || !bytes.Equal(p.Result, result) {
				t.Fatalf("saved history changed: %+v, err=%v", p, err)
			}
		})
	}
}

func TestDoneMergeRecoveryConfirmsOnlyValidMatchingResults(t *testing.T) {
	const id = "149-aabbccdd"
	const repo = "owner/project"
	const head = "1111111111111111111111111111111111111111"
	const sentHead = "2222222222222222222222222222222222222222"
	const merged = `{"status":"merged","mergeCommit":"` + sentHead + `"}`
	const cancelled = `{"status":"cancelled","message":"cancelled before posting"}`
	const failed = `{"status":"failed","message":"saved result","attempt":9007199254740992}`
	request := monitorRequest{ID: id, Kind: "merge_manual", Repo: repo, Payload: json.RawMessage(`{"number":1,"head":"` + head + `"}`)}
	for _, tc := range []struct {
		name, stage, local, remote, owner string
		pullFault                         string
		changePayload, assigned, wantPull bool
		wantError, wantConfirmation       bool
	}{
		{name: "different result", stage: "result", local: failed, remote: cancelled, wantError: true},
		{name: "different number beyond float precision", stage: "result", local: failed, remote: `{"status":"failed","message":"saved result","attempt":9007199254740993}`, wantError: true},
		{name: "omitted result", stage: "result", local: failed, wantError: true},
		{name: "null result", stage: "result", local: failed, remote: "null", wantError: true},
		{name: "non-object result", stage: "result", local: failed, remote: "[]", wantError: true},
		{name: "empty result object", stage: "result", local: failed, remote: "{}", wantError: true},
		{name: "nonterminal result", stage: "claimed", remote: `{"status":"running","message":"in progress"}`, wantError: true},
		{name: "invalid merge commit", stage: "posted", remote: `{"status":"merged","mergeCommit":"bad"}`, wantError: true},
		{name: "missing message", stage: "claimed", remote: `{"status":"cancelled"}`, wantError: true},
		{name: "claimed with accepted result", stage: "claimed", remote: cancelled, wantConfirmation: true},
		{name: "claimed with merged result", stage: "claimed", remote: merged, wantError: true},
		{name: "posted with matching PR result", stage: "posted", remote: merged, owner: "fixture", assigned: true, wantPull: true, wantConfirmation: true},
		{name: "posted with different merge commit", stage: "posted", remote: `{"status":"merged","mergeCommit":"` + head + `"}`, wantPull: true, wantError: true},
		{name: "posted with different PR head", stage: "posted", remote: merged, assigned: true, pullFault: "head", wantPull: true, wantError: true},
		{name: "posted with unreadable PR", stage: "posted", remote: merged, pullFault: "unreadable", wantPull: true, wantError: true},
		{name: "saved matching merge result", stage: "result", local: merged, remote: merged, wantConfirmation: true},
		{name: "foreign owner", stage: "claimed", remote: cancelled, owner: "other-worker"},
		{name: "different payload", stage: "claimed", remote: cancelled, changePayload: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := receivedRequest{monitorRequest: request, Status: "done", ClaimedBy: tc.owner, Result: json.RawMessage(tc.remote)}
			if tc.changePayload {
				current.Payload = json.RawMessage(`{"number":2,"head":"` + head + `"}`)
			}
			gets, pulls, nextKinds := 0, 0, 0
			transport := turnTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch {
				case r.Method == "GET" && !tc.assigned && r.URL.Path == "/api/v1/requests/"+id:
					gets++
					json.NewEncoder(w).Encode(map[string]any{"request": current})
				case r.Method == "GET" && tc.assigned && r.URL.Path == "/api/v1/requests/next" && r.URL.Query().Get("repo") == repo:
					switch r.URL.Query().Get("kind") {
					case "merge_manual":
						gets++
						json.NewEncoder(w).Encode(map[string]any{"request": current})
					case "pr_create":
						nextKinds++
						fmt.Fprint(w, `{"request":null}`)
					default:
						t.Errorf("unexpected request kind: %s", r.URL)
						http.NotFound(w, r)
					}
				case r.Method == "GET" && r.URL.Path == "/api/v1/repos/"+repo+"/pulls/1":
					pulls++
					if tc.pullFault == "unreadable" {
						w.WriteHeader(http.StatusForbidden)
						break
					}
					pull := gitea.Pull{Number: 1, Merged: true, State: "closed", MergeCommitSHA: sentHead}
					pull.Head.Ref, pull.Head.SHA, pull.Head.Repo.FullName = "chat/direct", sentHead, repo
					pull.Base.Ref, pull.Base.Repo.FullName = "main", repo
					if tc.pullFault == "head" {
						pull.Head.SHA = head
					}
					json.NewEncoder(w).Encode(pull)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
				return w.Result(), nil
			})
			oldTransport := http.DefaultTransport
			http.DefaultTransport = transport
			t.Cleanup(func() { http.DefaultTransport = oldTransport })
			e := newMergeRecoveryExecutor(t, transport)
			var err error
			e.Gitea, err = gitea.New("https://gitea.example", "fixture-token")
			if err != nil {
				t.Fatal(err)
			}
			if tc.assigned {
				current.CancelRequestedAt = "2026-12-05T00:00:00Z"
				e.Config.Repositories = []Repository{{Name: repo}}
				e.Config.Assignments.Implementers = map[string][]string{repo: {"fixture"}}
			}
			saved := &requestProgress{Request: request, Stage: tc.stage, Result: json.RawMessage(tc.local)}
			if tc.stage == "posted" {
				saved.Head, saved.Base, saved.Branch = sentHead, "main", "chat/direct"
			}
			if err := e.saveRequest(saved); err != nil {
				t.Fatal(err)
			}
			path := e.requests().File(id)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				cycle := &Executor{Config: e.Config, API: e.API, Gitea: e.Gitea}
				var err error
				if tc.assigned {
					err = cycle.ProcessBusyRequestsFor(context.Background(), []string{repo})
				} else {
					err = cycle.RecoverUnassignedMergeCancellations(context.Background())
				}
				if (err != nil) != tc.wantError || (err != nil && !strings.Contains(err.Error(), id)) {
					t.Fatalf("recovery error=%v, want error=%t with ID %s", err, tc.wantError, id)
				}
			}
			wantGets := 2
			if tc.wantConfirmation && !tc.assigned {
				wantGets = 1
			}
			if gets != wantGets {
				t.Errorf("GET=%d, want %d", gets, wantGets)
			}
			wantPulls := 0
			if tc.wantPull {
				wantPulls = 2
				if tc.wantConfirmation {
					wantPulls = 1
				}
			}
			if pulls != wantPulls {
				t.Errorf("PR GET=%d, want %d", pulls, wantPulls)
			}
			if tc.assigned && nextKinds != 2 {
				t.Errorf("pr_create GET=%d, want 2", nextKinds)
			}
			_, err = os.Stat(e.mergeConfirmationFile(saved))
			if tc.wantConfirmation && err != nil || !tc.wantConfirmation && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("confirmation file: err=%v, want confirmation=%t", err, tc.wantConfirmation)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("saved progress changed: before=%s after=%s, err=%v", before, after, err)
			}
		})
	}
}

func TestUnassignedMergeRecoveryChecksEachSavedRequest(t *testing.T) {
	const repo = "owner/old"
	requestFor := func(id string) monitorRequest {
		return monitorRequest{ID: id, Kind: "merge_manual", Repo: repo, Payload: json.RawMessage(`{"number":1,"head":"1111111111111111111111111111111111111111"}`)}
	}
	cases := []struct {
		id, fault  string
		get, error bool
	}{
		{"201-aabbccdd", "broken JSON", false, true},
		{"202-aabbccdd", "unreadable", false, true},
		{"203-aabbccdd", "saved ID mismatch", false, true},
		{"204-aabbccdd", "different ID", true, true},
		{"205-aabbccdd", "different repo", true, true},
		{"206-aabbccdd", "different payload", true, true},
		{"207-aabbccdd", "different kind", true, true},
		{"208-aabbccdd", "not found", true, false},
		{"209-aabbccdd", "temporary error", true, true},
		{"210-aabbccdd", "different host", true, false},
		{"211-aabbccdd", "no cancellation", true, false},
		{"212-aabbccdd", "assigned", false, false},
		{"213-aabbccdd", "different saved kind", false, false},
		{"214-aabbccdd", "disappeared", false, false},
		{"215-aabbccdd", "valid", true, false},
		{"216-aabbccdd", "existing result", true, false},
		{"217-aabbccdd", "queued", true, false},
	}
	var posts []string
	var disappearingFile string
	gets := map[string]int{}
	faults := map[string]string{}
	e := newMergeRecoveryExecutor(t, func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		path := strings.TrimPrefix(r.URL.Path, "/api/v1/requests/")
		id, isResult := strings.CutSuffix(path, "/result")
		fault, known := faults[id]
		switch {
		case !known:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		case r.Method == "POST" && isResult:
			posts = append(posts, id)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "GET" && !isResult:
			gets[id]++
			current := receivedRequest{monitorRequest: requestFor(id), ClaimedBy: "fixture", Status: "claimed", CancelRequestedAt: "2026-12-05T00:00:00Z"}
			switch fault {
			case "different ID":
				current.ID = "999-aabbccdd"
			case "different repo":
				current.Repo = "other/repo"
			case "different payload":
				current.Payload = json.RawMessage(`{"number":2,"head":"1111111111111111111111111111111111111111"}`)
			case "different kind":
				current.Kind = "pr_create"
			case "not found":
				// The scan has already listed the file, but has yet to read it.
				if err := os.Remove(disappearingFile); err != nil {
					t.Error(err)
				}
				w.WriteHeader(http.StatusNotFound)
				return w.Result(), nil
			case "temporary error":
				w.WriteHeader(http.StatusServiceUnavailable)
				return w.Result(), nil
			case "different host":
				current.ClaimedBy = "other-worker"
			case "no cancellation":
				current.CancelRequestedAt = ""
			case "existing result":
				current.Result = json.RawMessage(`{"status":"cancelled"}`)
			case "queued":
				current.Status = "queued"
			}
			json.NewEncoder(w).Encode(map[string]any{"request": current})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
		return w.Result(), nil
	})
	e.Config.Repositories = []Repository{{Name: "owner/assigned"}}
	e.Config.Assignments.Implementers = map[string][]string{"owner/assigned": {"fixture"}}
	store := e.requests()
	for _, tc := range cases {
		faults[tc.id] = tc.fault
		init := &requestProgress{Request: requestFor(tc.id), Stage: "claimed"}
		switch tc.fault {
		case "assigned":
			init.Request.Repo = "Owner/Assigned"
		case "different saved kind":
			init.Request.Kind = "pr_create"
		}
		if err := store.Save(init); err != nil {
			t.Fatal(err)
		}
		switch tc.fault {
		case "broken JSON":
			if err := os.WriteFile(store.File(tc.id), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		case "unreadable":
			if err := os.Chmod(store.File(tc.id), 0); err != nil {
				t.Fatal(err)
			}
		case "saved ID mismatch":
			init.Request.ID = "999-aabbccdd"
			if err := os.WriteFile(store.File(tc.id), encode(init), 0600); err != nil {
				t.Fatal(err)
			}
		case "disappeared":
			disappearingFile = store.File(tc.id)
		}
	}
	err := e.RecoverUnassignedMergeCancellations(context.Background())
	for _, tc := range cases {
		if (gets[tc.id] == 1) != tc.get || gets[tc.id] > 1 || strings.Contains(fmt.Sprint(err), tc.id) != tc.error {
			t.Errorf("%s: GET=%d, errors=%v", tc.fault, gets[tc.id], err)
		}
	}
	if !slices.Equal(posts, []string{"215-aabbccdd"}) {
		t.Fatalf("results went to %v", posts)
	}
}
