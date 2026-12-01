package execution

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"

	"issue-desk-worker/internal/gitwork"
	"issue-desk-worker/internal/journal"
)

func (c *WorkspaceCleaner) cleanupRecoveredJob(ctx context.Context, config gitwork.Config, r journal.Record, limit int) int {
	p := r.Recovery
	if p != nil && (r.Tree != p.Tree || p.Branch != r.Branch || p.OldTree == p.Tree || p.Tree != gitwork.RecoveryTree(config, r.Repo, r.ID, p.Generation, p.Epoch)) {
		cleanupFailure(r.ID, "復旧先の片付け対象確認", errors.New("保存記録が一致しません"))
		return 1
	}
	recoveries := append([]journal.WorkspaceRecovery(nil), r.RetiredRecoveries...)
	if p != nil {
		recoveries = append(recoveries, *p)
	}
	if r.PendingRecovery != nil {
		if r.Tree != r.PendingRecovery.OldTree || r.Branch != r.PendingRecovery.Branch || r.Head != r.PendingRecovery.Head || p != nil {
			cleanupFailure(r.ID, "復旧予定の片付け対象確認", errors.New("保存記録が一致しません"))
			return 1
		}
		recoveries = append(recoveries, *r.PendingRecovery)
	}
	retries := append([]int(nil), r.RetiredRetryTrees...)
	if r.RetryTreeGeneration != nil {
		retries = append(retries, *r.RetryTreeGeneration)
	}
	for _, generation := range retries {
		if generation < 0 || generation > r.Generation {
			cleanupFailure(r.ID, "再試行先の片付け対象確認", errors.New("保存記録が一致しません"))
			return 1
		}
	}
	oldTrees := map[string]bool{}
	for _, recovery := range recoveries {
		if recovery.Generation < 0 || recovery.Epoch < 1 || recovery.Tree != gitwork.RecoveryTree(config, r.Repo, r.ID, recovery.Generation, recovery.Epoch) {
			cleanupFailure(r.ID, "復旧先の片付け対象確認", errors.New("保存記録が一致しません"))
			return 1
		}
		oldTrees[recovery.OldTree] = true
	}
	if r.Recovery == nil && r.PendingRecovery == nil && r.RetryTreeGeneration == nil {
		oldTrees[r.Tree] = true
	}
	for tree := range oldTrees {
		if _, err := gitwork.CleanupWorkspaceExists(config, r.Repo, r.ID, tree); err == nil {
			continue
		}
		valid := false
		for _, generation := range retries {
			if tree == gitwork.RetryTree(config, r.Repo, r.ID, generation) {
				_, err := gitwork.RetryWorkspaceExists(config, r.Repo, r.ID, generation, tree)
				valid = err == nil
			}
		}
		if !valid {
			cleanupFailure(r.ID, "復旧元の片付け対象確認", errors.New("保存記録が一致しません"))
			return 1
		}
	}
	issue, err := c.Executor.Gitea.Issue(ctx, r.Repo, r.Issue)
	if err != nil || issue.Number != r.Issue || (issue.State != "open" && issue.State != "closed") {
		cleanupFailure(r.ID, "Issueの確認", errors.New("Issueを確認できません"))
		return 1
	}
	if issue.State != "closed" {
		return 1
	}
	recheck := func() (bool, error) {
		fresh, err := c.Executor.Store.Load(r.ID)
		return err == nil && cleanupComplete(fresh) && fresh.Generation == r.Generation && fresh.Repo == r.Repo && fresh.Issue == r.Issue && fresh.Tree == r.Tree && reflect.DeepEqual(fresh.Recovery, p) && reflect.DeepEqual(fresh.PendingRecovery, r.PendingRecovery) && reflect.DeepEqual(fresh.RetryTreeGeneration, r.RetryTreeGeneration) && reflect.DeepEqual(fresh.RetiredRetryTrees, r.RetiredRetryTrees) && reflect.DeepEqual(fresh.RetiredRecoveries, r.RetiredRecoveries), err
	}
	clean := true
	report := func(label string, err error) {
		if errors.Is(err, gitwork.ErrWorkspaceDirty) {
			clean = false
			c.keep(fmt.Sprintf("仕事%d (%s)", r.ID, label))
		} else if err != nil {
			clean = false
			cleanupFailure(r.ID, "復旧作業ツリーの削除", err)
		}
	}
	attempts := 0
	type candidate struct {
		tree    string
		cleanup func() error
		label   string
	}
	var candidates []candidate
	add := func(tree string, cleanup func() error, label string) {
		candidates = append(candidates, candidate{tree, cleanup, label})
	}
	visit := func(item candidate) bool {
		if _, err := os.Lstat(item.tree); errors.Is(err, os.ErrNotExist) {
			return true
		}
		if attempts >= limit || ctx.Err() != nil {
			clean = false
			return false
		}
		attempts++
		report(item.label, item.cleanup())
		return true
	}
	oldList := make([]string, 0, len(oldTrees))
	for old := range oldTrees {
		oldList = append(oldList, old)
	}
	sort.Strings(oldList)
	for _, old := range oldList {
		if _, err := gitwork.CleanupWorkspaceExists(config, r.Repo, r.ID, old); err == nil {
			add(old, func() error { return gitwork.CleanupPreservedWorkspace(ctx, config, r.Repo, r.ID, old, recheck) }, "旧ツリー")
		}
	}
	for _, generation := range retries {
		tree := gitwork.RetryTree(config, r.Repo, r.ID, generation)
		add(tree, func() error {
			return gitwork.CleanupRetryWorkspace(ctx, config, r.Repo, r.ID, generation, tree, recheck)
		}, "再試行先")
	}
	for _, recovery := range recoveries {
		add(recovery.Tree, func() error {
			return gitwork.CleanupRecoveryWorkspace(ctx, config, r.Repo, r.ID, recovery.Generation, recovery.Epoch, recovery.Tree, recheck)
		}, "復旧先")
	}
	if len(candidates) > 0 {
		if c.recoveryCursor == nil {
			c.recoveryCursor = make(map[int64]int)
		}
		start := c.recoveryCursor[r.ID] % len(candidates)
		for i := 0; i < len(candidates); i++ {
			index := (start + i) % len(candidates)
			if !visit(candidates[index]) {
				c.recoveryCursor[r.ID] = index
				break
			}
			c.recoveryCursor[r.ID] = (index + 1) % len(candidates)
		}
	}
	if !clean {
		return max(1, attempts)
	}
	valid, err := recheck()
	if err != nil || !valid {
		return max(1, attempts)
	}
	shared, err := c.Executor.branchStillUsed(r)
	if err != nil {
		mergedBranchFailure(r.PR, "同じIssueの仕事の確認")
		return max(1, attempts)
	}
	if shared {
		return max(1, attempts)
	}
	if step, err := c.Executor.removeMergedBranch(ctx, r.Repo, r.PR, r.Branch); err != nil {
		if transientGitea(err) || pushConnectionFailed(err) {
			cleanupFailure(r.ID, "マージ済みブランチ: "+step, err)
		} else {
			mergedBranchFailure(r.PR, step)
		}
	}
	return max(1, attempts)
}
