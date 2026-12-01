package execution

import (
	"errors"
	"time"

	"issue-desk-worker/internal/gitwork"
)

// open retries required continuations and checks ownership before each retry.
func (o *continuationOpen) open(config gitwork.Config) (*gitwork.Workspace, error, error) {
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
		workspace, err = gitwork.Open(o.ctx, config, o.d.Repo, o.base, o.r.Branch, o.d.ID)
		if err == nil {
			return workspace, nil, nil
		}
		if errors.Is(err, gitwork.ErrMirrorCorrupt) {
			return nil, err, nil
		}
	}
	if ctxErr := o.ctx.Err(); ctxErr != nil {
		return nil, nil, ctxErr
	}
	return nil, err, nil
}
