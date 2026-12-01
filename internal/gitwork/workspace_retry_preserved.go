package gitwork

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"issue-desk-worker/internal/gitea"
)

// RetryTree identifies the separate tree used after preserving an earlier tree.
func RetryTree(c Config, repo string, id int64, generation int) string {
	return filepath.Join(c.Root, "workspaces", strings.ReplaceAll(repo, "/", "__"), fmt.Sprintf("job-%d-retry-%d", id, generation))
}

func OpenPreservedRetry(ctx context.Context, c Config, repo, base, branch string, id int64, generation int) (*Workspace, error) {
	if !filepath.IsAbs(c.Root) || !gitea.ValidRepo(repo) || id < 1 || generation < 0 || !validBranch(branch) || !strings.HasPrefix(branch, "codex/") || base == "" || strings.HasPrefix(base, "-") {
		return nil, errors.New("再試行の指定が不正です")
	}
	if err := cleanupDirectory(filepath.Dir(RetryTree(c, repo, id, generation))); err != nil {
		return nil, err
	}
	if _, err := RetryWorkspaceExists(c, repo, id, generation, RetryTree(c, repo, id, generation)); err != nil {
		return nil, err
	}
	return open(ctx, c, repo, base, branch, fmt.Sprintf("job-%d-retry-%d", id, generation), false)
}

// PreparePreservedRetry checks the destination without altering any existing tree.
func PreparePreservedRetry(ctx context.Context, c Config, repo string, id int64, generation int, branch string) error {
	if !filepath.IsAbs(c.Root) || !gitea.ValidRepo(repo) || id < 1 || generation < 0 || !validBranch(branch) || !strings.HasPrefix(branch, "codex/") {
		return errors.New("再試行の指定が不正です")
	}
	lock := repositoryLock(c.Root + "/" + repo)
	lock.Lock()
	defer lock.Unlock()
	mirror := filepath.Join(c.Root, "control", "repos", strings.ReplaceAll(repo, "/", "__")+".git")
	if err := cleanupDirectory(mirror); err != nil {
		return err
	}
	if err := cleanupDirectory(filepath.Dir(RetryTree(c, repo, id, generation))); err != nil {
		return err
	}
	if _, err := os.Lstat(RetryTree(c, repo, id, generation)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("再試行先が既に存在します")
	}
	if err := fetchMirror(ctx, c, repo, mirror); err != nil {
		return err
	}
	localExists, remoteExists := false, false
	for i, ref := range []string{"refs/heads/" + branch, "refs/remotes/origin/" + branch} {
		out, err := c.Run(ctx, c.Root, "--git-dir", mirror, "show-ref", "--verify", "--quiet", ref)
		if err != nil || (out.Code != 0 && out.Code != 1) {
			return errors.New("再試行の枝を確認できません")
		}
		if i == 0 {
			localExists = out.Code == 0
		} else {
			remoteExists = out.Code == 0
		}
	}
	if remoteExists {
		return ErrRetryBranchExists
	}
	if localExists {
		return ErrLocalRetryBranchExists
	}
	return nil
}

func RetryWorkspaceExists(c Config, repo string, id int64, generation int, tree string) (bool, error) {
	if !filepath.IsAbs(c.Root) || !gitea.ValidRepo(repo) || id < 1 || generation < 0 || tree != RetryTree(c, repo, id, generation) {
		return false, errors.New("再試行先の配置が一致しません")
	}
	if err := cleanupDirectory(tree); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func CleanupRetryWorkspace(ctx context.Context, c Config, repo string, id int64, generation int, tree string, recheck func() (bool, error)) error {
	return cleanupTree(ctx, c, repo, tree, func() (bool, error) { return RetryWorkspaceExists(c, repo, id, generation, tree) }, preserveIgnored(ctx, c, tree, recheck))
}

// CleanupPreservedWorkspace also keeps ignored files from the recovered source.
func CleanupPreservedWorkspace(ctx context.Context, c Config, repo string, id int64, tree string, recheck func() (bool, error)) error {
	return cleanupTree(ctx, c, repo, tree, func() (bool, error) { return CleanupWorkspaceExists(c, repo, id, tree) }, preserveIgnored(ctx, c, tree, recheck))
}

func preserveIgnored(ctx context.Context, c Config, tree string, recheck func() (bool, error)) func() (bool, error) {
	return func() (bool, error) {
		if recheck == nil {
			return false, errors.New("片付け対象を再確認できません")
		}
		valid, err := recheck()
		if err != nil {
			return false, err
		}
		if !valid {
			return false, errors.New("片付け対象の保存記録が変わりました")
		}
		out, err := c.Local(ctx, tree, 5*time.Minute, "status", "--porcelain", "-z", "--ignored", "--untracked-files=all")
		if err != nil || out.Code != 0 {
			return false, errors.New("片付け対象の変更を確認できません")
		}
		if out.Out != "" {
			return false, ErrWorkspaceDirty
		}
		return true, nil
	}
}
