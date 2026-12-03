package gitwork

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"issue-desk-worker/internal/gitea"
)

// ErrPullHeadChanged indicates that the fetched PR ref disagrees with the
// authorized head.
var ErrPullHeadChanged = errors.New("取得したPRの先頭が依頼時から変わっています")

// PullHeadRef is the Gitea ref for the given PR in its base repository.
func PullHeadRef(number int64) string { return fmt.Sprintf("refs/pull/%d/head", number) }

// OpenMergeRequest opens a detached tree from a remote branch for merge
// outcome verification.
func OpenMergeRequest(ctx context.Context, c Config, repo, base, branch, id string) (*Workspace, error) {
	return openMergeRequest(ctx, c, repo, base, branch, id, func(*Workspace) (string, error) {
		return "refs/remotes/origin/" + branch, nil
	})
}

// OpenPullMergeRequest fetches the PR's own ref, then opens a detached tree
// only at the authorized head.
func OpenPullMergeRequest(ctx context.Context, c Config, repo, base, branch, id string, number int64, expected string) (*Workspace, error) {
	if number < 1 || !ValidSHA(expected) {
		return nil, errors.New("マージ依頼のPR番号またはheadが不正です")
	}
	return openMergeRequest(ctx, c, repo, base, branch, id, func(w *Workspace) (string, error) {
		// Full ref names can still match a branch or tag via Git's shorthand
		// lookup. Exclude those namespaces and require a fresh FETCH_HEAD.
		args := []string{"--git-dir", w.Mirror, "fetch", "--no-tags", "--refmap=", "origin", PullHeadRef(number),
			"^refs/heads/*", "^refs/tags/*", "^refs/remotes/*", "^refs/refs/*"}
		if _, err := c.checked(ctx, c.Root, args...); err != nil {
			return "", err
		}
		fetched, err := os.ReadFile(filepath.Join(w.Mirror, "FETCH_HEAD"))
		if err != nil {
			return "", err
		}
		head, _, ok := strings.Cut(string(fetched), "\t")
		if !ok || !ValidSHA(head) {
			return "", errors.New("取得したPRのhead参照を確認できません")
		}
		if head != expected {
			return "", ErrPullHeadChanged
		}
		objectType, err := c.checked(ctx, c.Root, "--git-dir", w.Mirror, "cat-file", "-t", head)
		if err != nil {
			return "", err
		}
		if objectType != "commit" {
			return "", errors.New("取得したPRのheadがコミットではありません")
		}
		return head, nil
	})
}

// Every attempt uses its own worktree so the author's local branch and any
// previous attempt's changes are kept.
func openMergeRequest(ctx context.Context, c Config, repo, base, branch, id string, start func(*Workspace) (string, error)) (_ *Workspace, err error) {
	if !gitea.ValidRepo(repo) || !ValidRequestID(id) || !validBranch(branch) || !validBranch(base) {
		return nil, errors.New("マージ依頼の作業枝が不正です")
	}
	lock := repositoryLock(c.Root + "/" + repo)
	lock.Lock()
	defer lock.Unlock()

	treeID := "request-" + id
	w, err := openFetchedWorkspace(ctx, c, repo, base, branch, treeID)
	if err != nil {
		return nil, err
	}
	head, err := start(w)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(w.Tree), 0700); err != nil {
		return nil, err
	}
	w.Tree, err = os.MkdirTemp(filepath.Dir(w.Tree), treeID+"-merge-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			discardMergeTree(ctx, c, w.Mirror, w.Tree)
		}
	}()
	if _, err := c.checked(ctx, c.Root, "--git-dir", w.Mirror, "worktree", "add", "--detach", w.Tree, head); err != nil {
		return nil, err
	}
	if err := validateWorkspaceFiles(ctx, w); err != nil {
		return nil, err
	}
	return w, nil
}
