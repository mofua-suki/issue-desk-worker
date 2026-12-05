package execution

import (
	"errors"
	"time"

	"issue-desk-worker/internal/gitwork"
)

// open retries required continuations and checks ownership before each retry.
func (o *continuationOpen) open(config gitwork.Config) (*gitwork.Workspace, error, error) {
	if o.r.PendingRecovery != nil || o.r.Recovery != nil {
		if err := gitwork.PrepareRecoveryMirror(o.ctx, config, o.d.Repo); err != nil {
			return nil, err, nil
		}
	}
	if o.r.PendingRecovery != nil {
		return o.recoverWorkspace(config)
	}
	attempts := 1
	if o.required {
		attempts = 3
	}
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(100 * time.Millisecond)
			select {
			case <-o.ctx.Done():
				timer.Stop()
				return nil, nil, o.ctx.Err()
			case <-timer.C:
			}
			if err := o.fence(o.ctx); err != nil {
				return nil, nil, err
			}
		}
		if err := o.ctx.Err(); err != nil {
			return nil, nil, err
		}
		var workspace *gitwork.Workspace
		if o.r.Recovery != nil {
			workspace, err = o.openRecordedRecovery(config)
		} else if o.r.RetryTreeGeneration != nil {
			if o.r.Tree != "" && o.r.Tree != gitwork.RetryTree(config, o.d.Repo, o.d.ID, *o.r.RetryTreeGeneration) {
				err = errors.New("保存済み再試行先が一致しません")
			} else {
				workspace, err = gitwork.OpenPreservedRetry(o.ctx, config, o.d.Repo, o.base, o.r.Branch, o.d.ID, *o.r.RetryTreeGeneration)
			}
		} else {
			workspace, err = gitwork.Open(o.ctx, config, o.d.Repo, o.base, o.r.Branch, o.d.ID)
		}
		if err == nil {
			return workspace, nil, nil
		}
		if gitwork.IsMirrorTerminal(err) {
			return nil, err, nil
		}
	}
	if ctxErr := o.ctx.Err(); ctxErr != nil {
		return nil, nil, ctxErr
	}
	if o.required && o.r.Recovery == nil {
		workspace, recoveryErr, boundaryErr := o.recoverWorkspace(config)
		if ctxErr := o.ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		if boundaryErr != nil {
			return nil, nil, boundaryErr
		}
		if recoveryErr == nil {
			return workspace, nil, nil
		}
		return nil, errors.Join(err, recoveryErr), nil
	}
	return nil, err, nil
}
