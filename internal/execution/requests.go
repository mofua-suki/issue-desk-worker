package execution

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"issue-desk-worker/internal/atomicfile"
	"issue-desk-worker/internal/gitea"
	"issue-desk-worker/internal/gitwork"
	"issue-desk-worker/internal/intake"
	"issue-desk-worker/internal/requeststore"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

// Request progress is kept by requeststore; these names keep the existing
// uses in this package.
type (
	monitorRequest  = requeststore.Request
	requestProgress = requeststore.Progress
)

type receivedRequest struct {
	monitorRequest
	CancelRequestedAt string          `json:"cancelRequestedAt"`
	Status            string          `json:"status"`
	ClaimedBy         string          `json:"claimedBy"`
	Result            json.RawMessage `json:"result"`
}

func (r receivedRequest) mergeCancellationRequested() bool {
	return r.Kind == "merge_manual" && r.CancelRequestedAt != ""
}

func (e *Executor) requests() requeststore.Store { return requeststore.Under(e.Config.RuntimeDir) }
func (e *Executor) saveRequest(p *requestProgress) error {
	return e.requests().Save(p)
}
func (e *Executor) loadRequest(r monitorRequest) (*requestProgress, error) {
	return e.requests().Load(r)
}

func (e *Executor) requestRepos() []string {
	repos := []string{}
	if e.Config.TestOnly() {
		return repos
	}
	for _, r := range e.Config.Repositories {
		for name, hosts := range e.Config.Assignments.Implementers {
			if strings.EqualFold(name, r.Name) && slices.Contains(hosts, e.Config.Host) {
				repos = append(repos, r.Name)
				break
			}
		}
	}
	return repos
}

// ジョブと同じ直列実行枠で処理し、結果の応答を失っても同じ保存済み結果を返す。
// A notice that cannot be sent yet is reported with the outcome but does not
// keep the requests waiting; it is retried on the next cycle.
func (e *Executor) ProcessRequestsFor(ctx context.Context, eligible []string) error {
	return e.ProcessRequestsWithFullTestFor(ctx, eligible, true, nil)
}

func (e *Executor) ProcessRequestsWithFullTestFor(ctx context.Context, eligible []string, allowFullTest bool, startFullTest requeststore.StartFullTest) error {
	notices := e.recoverNotifications(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if notices != nil {
		notices = fmt.Errorf("未送信の通知を送れません（次の周期で再試行します）: %w", notices)
	}
	kinds := []string{"merge_manual", "pr_create", "pr_close"}
	if allowFullTest {
		kinds = append(kinds, "full_test")
	}
	return errors.Join(notices, e.processRequests(ctx, eligible, kinds, false, startFullTest))
}

// ProcessBusyRequestsFor は、ジョブが動いている最中のリポジトリや枠が埋まったPCでも処理する依頼を受ける。
// 手動マージは依頼者が割り込みより先を求めているので待たせない。マージは依頼ごとの作業ツリーで検証し、
// リポジトリに1つのマージの番を取ってから行う。動いているジョブの取り込み直しは許容する。
// PR作成はブランチ指定だけで、パッチ指定のPR作成・固定テストはジョブと同じ直列の枠(ProcessRequestsFor)で処理する。
func (e *Executor) ProcessBusyRequestsFor(ctx context.Context, busy []string) error {
	return e.processRequests(ctx, busy, []string{"merge_manual", "pr_create"}, true, nil)
}
func (e *Executor) processRequests(ctx context.Context, eligible []string, kinds []string, busy bool, startFullTest requeststore.StartFullTest) error {
	next := &e.requestsNext
	if busy {
		next = &e.busyRequestsNext
	}
	if time.Now().Before(*next) {
		return nil
	}
	*next = time.Now().Add(15 * time.Second)
	assigned := e.requestRepos()
	repos := []string{}
	for _, repo := range assigned {
		if slices.Contains(eligible, repo) {
			repos = append(repos, repo)
		}
	}
	// A failure in one kind is kept and the next kind is still tried, so one
	// stuck request does not hold back the others.
	var failures []error
	if slices.Contains(kinds, "merge_manual") {
		failures = append(failures, e.recoverUnassignedMergeCancellations(ctx, assigned))
	}
	if len(repos) == 0 {
		return errors.Join(failures...)
	}
	for _, kind := range kinds {
		q := url.Values{"kind": []string{kind}, "repo": repos}
		var out struct {
			Request *receivedRequest `json:"request"`
		}
		if err := e.API.Call(ctx, "GET", "/api/v1/requests/next?"+q.Encode(), nil, &out); err != nil {
			failures = append(failures, fmt.Errorf("%sの依頼を受け取れません: %w", kind, err))
			continue
		}
		if out.Request == nil {
			continue
		}
		r := out.Request.monitorRequest
		if !gitwork.ValidRequestID(r.ID) || r.Kind != kind || !slices.Contains(repos, r.Repo) {
			failures = append(failures, fmt.Errorf("受付からの%sの依頼%sの対象が不正です", kind, clip(r.ID, 80)))
			continue
		}
		if out.Request.mergeCancellationRequested() {
			// Load would create a claimed record even if the previous attempt is unknown.
			saved, err := readSavedRequest(e.requests(), r.ID)
			if saved != nil {
				var sent bool
				sent, err = e.reconcileMergeCancellation(ctx, saved, out.Request)
				if sent {
					return errors.Join(append(failures, err)...)
				}
			}
			failures = append(failures, err)
			continue
		}
		progress, err := e.loadRequest(r)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if kind == "merge_manual" && e.mergeResultConfirmed(progress) {
			continue
		}
		if busy && kind == "pr_create" && len(progress.Result) == 0 {
			var p prPayload
			if json.Unmarshal(r.Payload, &p) != nil || p.Patch != "" {
				// 作業ツリーを使う依頼は、ジョブの終わりまで待ちへ戻す。
				return errors.Join(append(failures, e.releaseRequestIgnored(ctx, r.ID))...)
			}
		}
		if len(progress.Result) == 0 {
			if kind == "full_test" && startFullTest != nil && startFullTest(r.Repo,
				func(ctx context.Context) (func(context.Context) error, error) {
					result, err := e.fullTestRequest(ctx, r)
					if errors.Is(err, errRequestReleased) {
						return nil, nil
					}
					if err := e.saveRequestResult(progress, result, err); err != nil {
						return nil, err
					}
					return func(ctx context.Context) error { return e.sendRequestResult(ctx, progress) }, nil
				},
			) {
				return errors.Join(failures...)
			}
			var result map[string]any
			switch kind {
			case "pr_create":
				result, err = e.createRequestedPullProgress(ctx, progress)
			case "pr_close":
				result, err = e.closeRequestedPull(ctx, r)
			case "merge_manual":
				result, err = e.mergeRequestedPull(ctx, progress)
			case "full_test":
				result, err = e.fullTestRequest(ctx, r)
			}
			if errors.Is(err, errRequestReleased) {
				return errors.Join(failures...)
			}
			if err != nil && kind == "merge_manual" {
				limited, countErr := e.recordRequestFailure(progress, err)
				if countErr != nil {
					failures = append(failures, fmt.Errorf("依頼%sの失敗回数を保存できません: %w", r.ID, countErr))
				}
				if limited != nil {
					result, err = limited, nil
				}
			}
			if err := e.saveRequestResult(progress, result, err); err != nil {
				failures = append(failures, err)
				continue
			}
			if kind == "merge_manual" && result["status"] == "merged" {
				// The saved result is what a resume reports, so the PR is not re-read by head ref.
				var p struct {
					Number int64 `json:"number"`
				}
				if json.Unmarshal(r.Payload, &p) == nil {
					e.deleteMergedBranch(ctx, r.Repo, p.Number, progress.Branch)
				}
			}
		}
		if err := e.sendRequestResult(ctx, progress); err != nil {
			failures = append(failures, err)
			continue
		}
		return errors.Join(failures...)
	}
	return errors.Join(failures...)
}

// RecoverUnassignedMergeCancellations is the scheduler's request window when
// the worker has no assigned repositories. It only visits local request IDs.
func (e *Executor) RecoverUnassignedMergeCancellations(ctx context.Context) error {
	return e.recoverUnassignedMergeCancellations(ctx, e.requestRepos())
}

// The scheduler calls its maintenance windows serially. The assigned and
// unassigned windows select disjoint repositories, including while jobs run.
func (e *Executor) recoverUnassignedMergeCancellations(ctx context.Context, assigned []string) error {
	store := e.requests()
	entries, err := os.ReadDir(store.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !gitwork.ValidRequestID(id) {
			continue
		}
		saved, err := readSavedRequest(store, id)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if saved == nil || saved.Request.Kind != "merge_manual" ||
			slices.ContainsFunc(assigned, func(repo string) bool { return strings.EqualFold(repo, saved.Request.Repo) }) {
			continue
		}
		if err := e.recoverSavedMergeCancellation(ctx, saved); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func readSavedRequest(store requeststore.Store, id string) (*requestProgress, error) {
	info, err := os.Lstat(store.File(id))
	if err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("依頼%sの保存済み記録が通常のファイルではありません", id)
	}
	var saved *requestProgress
	if err == nil {
		saved, err = store.Saved(id)
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("依頼%sの保存済み記録を読めません: %w", id, err)
	case saved.Request.ID != id:
		return nil, fmt.Errorf("依頼%sの保存済み記録のIDが一致しません", id)
	default:
		return saved, nil
	}
}

func (e *Executor) recoverSavedMergeCancellation(ctx context.Context, saved *requestProgress) error {
	id := saved.Request.ID
	if e.mergeResultConfirmed(saved) {
		return nil
	}
	if err := validateSavedMergeRequest(saved); err != nil {
		return err
	}
	var out struct {
		Request *receivedRequest `json:"request"`
	}
	if err := e.API.Call(ctx, "GET", "/api/v1/requests/"+id, nil, &out); err != nil {
		var status *intake.APIError
		if errors.As(err, &status) && status.Status == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("依頼%sの取消を確認できません: %w", id, err)
	}
	_, err := e.reconcileMergeCancellation(ctx, saved, out.Request)
	return err
}

func validateSavedMergeRequest(saved *requestProgress) error {
	r := saved.Request
	var payload mergeRequestPayload
	if !gitea.ValidRepo(r.Repo) || json.Unmarshal(r.Payload, &payload) != nil ||
		payload.Number < 1 || !gitwork.ValidSHA(payload.Head) {
		return fmt.Errorf("依頼%sの保存済みマージ対象が不正です", r.ID)
	}
	switch saved.Stage {
	case "claimed", "posted":
	case "result":
		if !hasJSON(saved.Result) {
			return fmt.Errorf("依頼%sの保存済み結果がありません", r.ID)
		}
	default:
		return fmt.Errorf("依頼%sの保存済み処理段階が不正です", r.ID)
	}
	return nil
}

func (e *Executor) reconcileMergeCancellation(ctx context.Context, saved *requestProgress, current *receivedRequest) (bool, error) {
	id := saved.Request.ID
	if current == nil {
		return false, fmt.Errorf("依頼%sの受付応答に依頼がありません", id)
	}
	if field := requeststore.Mismatch(saved.Request, current.monitorRequest); field != "" {
		return false, fmt.Errorf("保存済みの依頼%sと受付の内容が一致しません（%sが違います）", id, field)
	}
	if current.ClaimedBy != "" && current.ClaimedBy != e.Config.Host {
		return false, nil
	}
	if e.mergeResultConfirmed(saved) {
		return false, nil
	}
	if err := validateSavedMergeRequest(saved); err != nil {
		return false, err
	}
	switch current.Status {
	case "done":
		result, mergeCommit := canonicalMergeResult(current.Result)
		if result == nil {
			return false, fmt.Errorf("依頼%sの受付の確定結果がないか不正です", id)
		}
		if hasJSON(saved.Result) {
			local, _ := canonicalMergeResult(saved.Result)
			if !sameMergeResult(result, local) {
				return false, fmt.Errorf("依頼%sの受付の確定結果と保存済み結果が一致しません", id)
			}
		} else if mergeCommit != "" {
			if saved.Stage != "posted" {
				return false, fmt.Errorf("依頼%sの受付はマージ済みですが、送信済みマージ記録がありません", id)
			}
			observed, err := e.cancelledMergeResult(ctx, saved)
			if err != nil {
				return false, fmt.Errorf("依頼%sの受付のマージ結果をPRと照合できません: %w", id, err)
			}
			if observed["mergeCommit"] != mergeCommit {
				return false, fmt.Errorf("依頼%sの受付のマージ結果をPRで確認できません", id)
			}
		}
		return false, e.confirmMergeResult(saved)
	case "", "claimed", "running":
	default:
		return false, nil
	}
	if current.ClaimedBy == "" || !current.mergeCancellationRequested() || hasJSON(current.Result) {
		return false, nil
	}
	if !hasJSON(saved.Result) {
		result, err := e.cancelledMergeResult(ctx, saved)
		if result == nil && err == nil {
			return false, nil
		}
		if err := e.saveRequestResult(saved, result, err); err != nil {
			return false, err
		}
	}
	if err := e.sendRequestResult(ctx, saved); err != nil {
		return false, err
	}
	return true, nil
}

func canonicalMergeResult(raw json.RawMessage) (result jsontext.Value, mergeCommit string) {
	var fields struct {
		Status      string `json:"status"`
		Message     string `json:"message"`
		MergeCommit string `json:"mergeCommit"`
	}
	if jsonv2.Unmarshal(raw, &fields) != nil {
		return nil, ""
	}
	switch fields.Status {
	case "merged":
		if !gitwork.ValidSHA(fields.MergeCommit) {
			return nil, ""
		}
		mergeCommit = fields.MergeCommit
	case "cancelled", "failed", "refused":
		if strings.TrimSpace(fields.Message) == "" {
			return nil, ""
		}
	default:
		return nil, ""
	}
	result = jsontext.Value(bytes.Clone(raw))
	if result.Canonicalize(jsontext.CanonicalizeRawInts(false), jsontext.CanonicalizeRawFloats(false)) != nil {
		return nil, ""
	}
	return result, mergeCommit
}

// Canonicalization aligns the object keys and strings. Compare alternate
// number spellings exactly so rounding cannot hide a different result.
func sameMergeResult(a, b jsontext.Value) bool {
	if b == nil {
		return false
	}
	if bytes.Equal(a, b) {
		return true
	}
	left := jsontext.NewDecoder(bytes.NewReader(a))
	right := jsontext.NewDecoder(bytes.NewReader(b))
	for {
		x, errX := left.ReadToken()
		y, errY := right.ReadToken()
		if errX != nil || errY != nil {
			return errX == io.EOF && errY == io.EOF
		}
		if x.Kind() != y.Kind() {
			return false
		}
		if x.String() == y.String() {
			continue
		}
		if x.Kind() != '0' {
			return false
		}
		m, okM := new(big.Rat).SetString(x.String())
		n, okN := new(big.Rat).SetString(y.String())
		if !okM || !okN || m.Cmp(n) != 0 {
			return false
		}
	}
}

// Keep confirmation beside the progress file so its stage and saved result
// remain available to other consumers. Bind the marker to the saved record.
func (e *Executor) mergeConfirmationFile(saved *requestProgress) string {
	return e.requests().File(saved.Request.ID) + ".confirmed"
}

func mergeConfirmation(saved *requestProgress) string {
	return fmt.Sprintf("%x", sha256.Sum256(encode(saved)))
}

func (e *Executor) mergeResultConfirmed(saved *requestProgress) bool {
	path := e.mergeConfirmationFile(saved)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := os.ReadFile(path)
	return err == nil && string(data) == mergeConfirmation(saved)
}

func (e *Executor) confirmMergeResult(saved *requestProgress) error {
	path := e.mergeConfirmationFile(saved)
	if err := atomicfile.Write(path, ".confirmed-", 0600, true, []byte(mergeConfirmation(saved)), nil); err != nil {
		var failure *atomicfile.Error
		if errors.As(err, &failure) && (failure.Stage == atomicfile.StageOpenDir || failure.Stage == atomicfile.StageSyncDir) {
			// A rename without a successful directory sync is unconfirmed.
			err = errors.Join(err, os.Remove(path))
		}
		return fmt.Errorf("依頼%sの結果確認を保存できません: %w", saved.Request.ID, err)
	}
	return nil
}

func (e *Executor) saveRequestResult(progress *requestProgress, result map[string]any, runErr error) error {
	if runErr != nil {
		return fmt.Errorf("依頼%sを処理できません: %w", progress.Request.ID, runErr)
	}
	progress.Result = encode(result)
	progress.Stage = "result"
	if err := e.saveRequest(progress); err != nil {
		return fmt.Errorf("依頼%sの結果を保存できません: %w", progress.Request.ID, err)
	}
	return nil
}

func (e *Executor) sendRequestResult(ctx context.Context, progress *requestProgress) error {
	if err := e.API.Call(ctx, "POST", fmt.Sprintf("/api/v1/requests/%s/result", progress.Request.ID), map[string]any{"result": progress.Result}, nil); err != nil {
		return fmt.Errorf("依頼%sの結果を送れません: %w", progress.Request.ID, err)
	}
	if progress.Request.Kind == "merge_manual" {
		return e.confirmMergeResult(progress)
	}
	return nil
}

func (e *Executor) releaseRequestIgnored(ctx context.Context, id string) error {
	if err := e.releaseRequest(ctx, id); err != nil && !errors.Is(err, errRequestReleased) {
		return err
	}
	return nil
}
func refusal(message string) map[string]any {
	return map[string]any{"status": "refused", "message": message}
}
