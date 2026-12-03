package execution

import (
	"context"
	"issue-desk-worker/internal/gitwork"
)

func (e *Executor) requestMergeWorkspace(ctx context.Context, r monitorRequest, base, branch string) (*gitwork.Workspace, error) {
	c := e.gitConfig()
	return gitwork.OpenMergeRequest(ctx, c, r.Repo, base, branch, r.ID)
}

func (m *requestedMerge) openPullWorkspace() (*gitwork.Workspace, error) {
	return gitwork.OpenPullMergeRequest(m.turnCtx, m.e.gitConfig(), m.r.Repo, m.repo.DefaultBranch, m.branch, m.r.ID, m.p.Number, m.head)
}
