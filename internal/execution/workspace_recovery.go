package execution

import (
	"context"
	"errors"
	"os"
	"reflect"

	"issue-desk-worker/internal/gitwork"
	"issue-desk-worker/internal/journal"
)

func (o *continuationOpen) openRecordedRecovery(c gitwork.Config) (*gitwork.Workspace, error) {
	p := o.r.Recovery
	if p == nil || p.Branch != o.r.Branch || p.Tree != o.r.Tree || p.Generation > o.d.Generation || p.Epoch < 1 || p.OldTree == p.Tree || p.Tree != gitwork.RecoveryTree(c, o.d.Repo, o.d.ID, p.Generation, p.Epoch) {
		return nil, errors.New("保存済み復旧先が一致しません")
	}
	if _, err := gitwork.RecoverySource(o.ctx, c, o.d.Repo, o.base, p.Branch, o.d.ID, p.OldTree, p.Head, o.r.RetryTreeGeneration); err != nil {
		return nil, err
	}
	return gitwork.OpenRecovery(o.ctx, c, o.d.Repo, o.base, p.Branch, o.d.ID, p.Generation, p.Epoch, p.Head, false, nil)
}

// recoverWorkspace only admits an independently verifiable source. The old
// tree and branch remain untouched, including their index and untracked files.
func (o *continuationOpen) recoverWorkspace(c gitwork.Config) (*gitwork.Workspace, error, error) {
	r := o.r
	saved, err := o.e.Store.Load(o.d.ID)
	if err != nil || saved == nil || saved.Recovery != nil || saved.Tree != r.Tree || saved.Repo != o.d.Repo || saved.Issue != o.d.Issue || saved.Branch != r.Branch || saved.Head != r.Head || !gitwork.ValidSHA(r.Head) || saved.Generation > o.d.Generation || !reflect.DeepEqual(saved.PendingRecovery, r.PendingRecovery) || !reflect.DeepEqual(saved.RetryTreeGeneration, r.RetryTreeGeneration) || !reflect.DeepEqual(saved.Usage, r.Usage) || saved.UsageSent != r.UsageSent || (hasJSON(saved.Result) && !reflect.DeepEqual(saved.Result, r.Result)) {
		return nil, errors.New("復旧元の保存記録を確認できません"), nil
	}
	pending := saved.PendingRecovery
	if pending != nil && (pending.OldTree != r.Tree || pending.Branch != r.Branch || pending.Head != r.Head || pending.Generation > o.d.Generation || pending.Generation < 0 || pending.Epoch < 1 || pending.Epoch > r.Epoch || pending.Tree != gitwork.RecoveryTree(c, o.d.Repo, o.d.ID, pending.Generation, pending.Epoch)) {
		return nil, errors.New("復旧予定の記録が一致しません"), nil
	}
	w, err := gitwork.RecoverySource(o.ctx, c, o.d.Repo, o.base, r.Branch, o.d.ID, r.Tree, r.Head, r.RetryTreeGeneration)
	if err != nil {
		return nil, err, nil
	}
	if err := w.Fetch(o.ctx); err != nil {
		return nil, err, nil
	}
	if o.d.HeadSHA != "" && continuationHeadCause(o.ctx, w, o.d.HeadSHA) != "" {
		return nil, errors.New("配布されたheadを確認できません"), nil
	}
	// Resolve every prior source without allowing a fast-forward of the old tree.
	refuseFollow := func(context.Context) error { return errors.New("復旧元の変更は禁止されています") }
	if cause, followed, err := o.e.checkContinuationSources(o.ctx, o.d, r, w, o.sources, refuseFollow, &o.diag); err != nil || cause != "" || followed {
		return nil, errors.New("継続元を確認できません"), nil
	}
	relation, err := w.TargetRelation(o.ctx, r.PR != 0 || r.PRCreationAttempted)
	if err != nil || relation != "included" {
		return nil, errors.New("公開先の枝を確認できません"), nil
	}
	var boundary error
	fence := func(ctx context.Context) error {
		checked, err := gitwork.RecoverySource(ctx, c, o.d.Repo, o.base, r.Branch, o.d.ID, r.Tree, r.Head, r.RetryTreeGeneration)
		if err != nil {
			return err
		}
		if o.d.HeadSHA != "" && continuationHeadCause(ctx, checked, o.d.HeadSHA) != "" {
			return errors.New("配布されたheadを再確認できません")
		}
		fresh, err := o.e.Store.Load(o.d.ID)
		if err != nil || fresh == nil || !reflect.DeepEqual(fresh, saved) {
			return errors.New("復旧元の保存記録が変わりました")
		}
		records, err := o.e.Store.ListIssue(o.d.Repo, o.d.Issue)
		if err != nil {
			return err
		}
		if cause, followed, err := o.e.checkContinuationSources(ctx, o.d, r, checked, activeContinuationSources(o.d, r, records), refuseFollow, &o.diag); err != nil || cause != "" || followed {
			return errors.New("継続元の再確認に失敗しました")
		}
		relation, err := checked.TargetRelation(ctx, r.PR != 0 || r.PRCreationAttempted)
		if err != nil || relation != "included" {
			return errors.New("公開先の再確認に失敗しました")
		}
		boundary = o.fence(ctx)
		if boundary != nil {
			return boundary
		}
		if pending == nil {
			pending = &journal.WorkspaceRecovery{OldTree: r.Tree, Tree: gitwork.RecoveryTree(c, o.d.Repo, o.d.ID, o.d.Generation, r.Epoch), Head: r.Head, Branch: r.Branch, Generation: o.d.Generation, Epoch: r.Epoch}
			saved.PendingRecovery = pending
			if err := o.e.Store.Save(saved); err != nil {
				return err
			}
			r.PendingRecovery = pending
		}
		boundary = o.fence(ctx)
		return boundary
	}
	generation, epoch := o.d.Generation, r.Epoch
	if pending != nil {
		generation, epoch = pending.Generation, pending.Epoch
	}
	path := gitwork.RecoveryTree(c, o.d.Repo, o.d.ID, generation, epoch)
	_, statErr := os.Lstat(path)
	var newTree *gitwork.Workspace
	if pending != nil && statErr == nil {
		if err = fence(o.ctx); err == nil {
			newTree, err = gitwork.OpenRecovery(o.ctx, c, o.d.Repo, o.base, r.Branch, o.d.ID, generation, epoch, r.Head, false, nil)
			if err == nil {
				actual, headErr := newTree.Head(o.ctx)
				if headErr != nil || actual != r.Head || newTree.CheckPristineRecovery(o.ctx) != nil {
					err = errors.New("復旧予定の作業ツリーを確認できません")
				}
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		err = errors.New("復旧先を確認できません")
	} else {
		newTree, err = gitwork.OpenRecovery(o.ctx, c, o.d.Repo, o.base, r.Branch, o.d.ID, generation, epoch, r.Head, true, fence)
	}
	if boundary != nil {
		return nil, nil, boundary
	}
	if err != nil {
		return nil, err, nil
	}
	if err := o.fence(o.ctx); err != nil {
		return nil, nil, err
	}
	if err := o.ctx.Err(); err != nil {
		return nil, nil, err
	}
	r.Recovery = pending
	r.PendingRecovery = nil
	r.Tree = newTree.Tree
	if err := o.e.Store.Save(r); err != nil {
		return nil, err, nil
	}
	return newTree, nil, nil
}
