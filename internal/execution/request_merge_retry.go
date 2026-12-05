package execution

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"issue-desk-worker/internal/gitea"
	"issue-desk-worker/internal/gitwork"
)

// permanentFailureLimit は、同じ確定的な原因で結果を出せずに終わった回数の上限。
// 達したら依頼を理由付きの failed で終え、同じ失敗の繰り返しを止める。
const permanentFailureLimit = 3

// permanentCause は、同じ依頼をやり直しても変わらない失敗の原因を、値を含まない固定の文で返す。
// 原因の比較に使うため、応答の本文・Gitの出力・URLなど毎回変わり得る値は入れない。
// 通信断・時間切れ・取消・5xx・429・受付との通信の失敗・制御用ミラーの失敗は確定的とせず、空を返す。
func permanentCause(err error) string {
	var refused *gitea.Error
	if errors.As(err, &refused) {
		switch refused.Status {
		case 401, 403, 404, 410, 422:
			// Error() は状態と呼び出しの型だけで、本文（Message）を含まない。
			return refused.Error()
		}
		return ""
	}
	// A mirror failure can come from concurrent writers or a damaged local copy; the
	// request itself is not at fault, so it is never counted toward failing it.
	var mirror *gitwork.MirrorFailure
	if gitwork.IsMirrorTerminal(err) || errors.As(err, &mirror) {
		return ""
	}
	var git *gitwork.GitCommandError
	if errors.As(err, &git) {
		if kind := permanentGitKind(git.Detail); kind != "" {
			return fmt.Sprintf("Git操作（%s）が失敗しました: %s", git.Subcommand, kind)
		}
	}
	return ""
}

// permanentGitKind は、Gitの標準エラーの末尾から、やり直しで変わらない失敗の種類を選ぶ。
func permanentGitKind(detail string) string {
	text := strings.ToLower(detail)
	for _, k := range []struct {
		kind  string
		marks []string
	}{
		{"認証・権限で拒否されました", []string{"returned error: 401", "returned error: 403", "http 401", "http 403", "authentication failed", "permission denied", "access denied"}},
		{"リポジトリが見つかりません", []string{"returned error: 404", "http 404", "repository not found", "does not appear to be a git repository"}},
		{"参照が見つかりません", []string{"invalid reference", "couldn't find remote ref", "not our ref", "unknown revision", "bad revision", "not a valid object name"}},
	} {
		for _, mark := range k.marks {
			if strings.Contains(text, mark) {
				return k.kind
			}
		}
	}
	return ""
}

// recordRequestFailure は、結果を出せずに終わった依頼の失敗を数える。同じ確定的な原因が
// permanentFailureLimit 回続いたら、送り手へ返す failed の結果を返す。確定的でない失敗は
// 回数を変えない（数え直しで上限を逃れない）。送信後の結果不明（posted）は数えない。
func (e *Executor) recordRequestFailure(progress *requestProgress, runErr error) (map[string]any, error) {
	if progress.Stage == "posted" {
		return nil, nil
	}
	cause := permanentCause(runErr)
	if cause == "" {
		return nil, nil
	}
	// 途中の段の記録は各段が保存したものを正とし、ここでは失敗の回数だけを書き足す。
	saved, err := e.loadRequest(progress.Request)
	if err != nil {
		return nil, err
	}
	if saved.FailureCause == cause {
		saved.FailureCount++
	} else {
		saved.FailureCause, saved.FailureCount = cause, 1
	}
	if err := e.saveRequest(saved); err != nil {
		return nil, err
	}
	progress.FailureCause, progress.FailureCount = saved.FailureCause, saved.FailureCount
	if progress.FailureCount < permanentFailureLimit {
		return nil, nil
	}
	return map[string]any{"status": "failed", "message": fmt.Sprintf("同じ確定的な原因の失敗が%d回続いたため、依頼を終えました: %s", progress.FailureCount, cause)}, nil
}

// mergeWithTransientRetry retries only a confirmed, transient refusal. A lost
// response or an unreadable result stays posted for the normal recovery path.
func (m *requestedMerge) mergeWithTransientRetry() (map[string]any, error) {
	e, ctx, r, p := m.e, m.turnCtx, m.r, m.p
	deadline := time.Now().Add(60 * time.Second)
	var actual gitea.Pull
	for attempts := 0; ; attempts++ {
		mergeErr := e.Gitea.Merge(ctx, r.Repo, p.Number, m.candidate)
		if mergeErr != nil {
			m.progress.MergeError = mergeErrorReason(e, mergeErr)
			if err := e.saveRequest(m.progress); err != nil {
				return nil, withMergeError(err, m.progress.MergeError)
			}
		}
		var err error
		actual, err = e.Gitea.Pull(m.ctx, r.Repo, p.Number)
		if err != nil {
			return nil, withMergeError(err, m.progress.MergeError)
		}
		var refusalErr *gitea.Error
		transient := errors.As(mergeErr, &refusalErr) && refusalErr.Status == 405 && strings.Contains(strings.ToLower(refusalErr.Message), "please try again later")
		if !transient || actual.Merged || actual.Number != p.Number || !samePull(actual, r.Repo, m.branch, m.repo.DefaultBranch, m.candidate) || actual.State != "open" || actual.Draft || attempts >= 59 || !time.Now().Before(deadline) {
			break
		}
		for polls := 0; ; polls++ {
			if polls >= 60 {
				return m.transientOutcome(actual)
			}
			wait := e.mergeRetryWait
			if wait == nil {
				wait = waitTransient
			}
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return m.transientOutcome(actual)
			}
			if err := wait(ctx, min(time.Second, remaining)); err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !time.Now().Before(deadline) {
				return m.transientOutcome(actual)
			}
			if err := m.renew(ctx); err != nil {
				return nil, err
			}
			actual, err = e.Gitea.Pull(ctx, r.Repo, p.Number)
			if err != nil {
				return nil, withMergeError(err, m.progress.MergeError)
			}
			if actual.Merged {
				return m.transientOutcome(actual)
			}
			if actual.Number != p.Number || actual.State != "open" || actual.Draft || !samePull(actual, r.Repo, m.branch, m.repo.DefaultBranch, m.candidate) {
				return refusal("テスト後にPRのhead・状態・マージ可能性が変わりました"), nil
			}
			// A confirmed refusal permits returning the request to the queue if base moved.
			if err := m.w.Fetch(ctx); err != nil {
				return nil, err
			}
			base, err := m.w.Base(ctx)
			if err != nil {
				return nil, err
			}
			if base != m.testedBase {
				m.progress.Stage = "claimed"
				if err := e.saveRequest(m.progress); err != nil {
					return nil, err
				}
				return nil, e.releaseRequest(m.ctx, r.ID)
			}
			found, err := e.hasChangesRequested(ctx, r.Repo, p.Number)
			if err != nil {
				return nil, err
			}
			if found {
				return refusal("変更要求のレビューが残っています"), nil
			}
			if err := m.renew(ctx); err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !time.Now().Before(deadline) {
				return m.transientOutcome(actual)
			}
			if actual.Mergeable {
				break
			}
		}
	}
	return m.transientOutcome(actual)
}

func (m *requestedMerge) transientOutcome(actual gitea.Pull) (map[string]any, error) {
	ancestor := func(commit string) (bool, error) { return mergeCommitDescendsFrom(m.ctx, m.w, m.candidate, commit) }
	return mergeOutcome(actual, m.p.Number, m.r.Repo, m.branch, m.repo.DefaultBranch, m.candidate, "マージ後のPRの結果を確認できません", m.progress.MergeError, ancestor)
}
