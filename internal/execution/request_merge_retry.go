package execution

import (
	"errors"
	"strings"
	"time"

	"issue-desk-worker/internal/gitea"
)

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
