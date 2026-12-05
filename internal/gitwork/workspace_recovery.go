package gitwork

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"issue-desk-worker/internal/gitea"
)

var ErrRecoveryHeadMismatch = errors.New("復旧先のheadが記録を含みません")

// CheckPristineRecovery is used only before an interrupted creation is adopted.
// Even ignored files must remain untouched if another process used the tree.
func (w *Workspace) CheckPristineRecovery(ctx context.Context) error {
	out, err := w.Config.Local(ctx, w.Tree, 5*time.Minute, "status", "--porcelain", "-z", "--untracked-files=all", "--ignored")
	if err != nil || out.Code != 0 || out.Out != "" {
		return errors.New("復旧予定の作業ツリーに変更があります")
	}
	return nil
}

// RecoveryTree names a job's separate detached tree without using an input path.
func RecoveryTree(c Config, repo string, id int64, generation int, epoch int64) string {
	return filepath.Join(c.Root, "workspaces", strings.ReplaceAll(repo, "/", "__"), fmt.Sprintf("job-%d-recovery-%d-%d", id, generation, epoch))
}

// RecoverySource verifies the old registered worktree and its uncommitted data.
// It never moves a branch, index, or file.
func RecoverySource(ctx context.Context, c Config, repo, base, branch string, id int64, tree, head string, retryGeneration *int) (*Workspace, error) {
	if !filepath.IsAbs(c.Root) || !gitea.ValidRepo(repo) || id < 1 || !ValidBranchShape(branch) || !strings.HasPrefix(branch, "codex/") || !ValidSHA(head) {
		return nil, errors.New("復旧元の指定が不正です")
	}
	var ok bool
	var err error
	if retryGeneration != nil {
		ok, err = RetryWorkspaceExists(c, repo, id, *retryGeneration, tree)
	} else {
		ok, err = CleanupWorkspaceExists(c, repo, id, tree)
	}
	if err != nil || !ok {
		return nil, errors.New("復旧元の作業ツリーを確認できません")
	}
	c.ReadOnlyStatus = true
	w := &Workspace{Config: c, Repo: repo, Default: base, Branch: branch, Tree: tree, Mirror: filepath.Join(c.Root, "control", "repos", strings.ReplaceAll(repo, "/", "__")+".git")}
	if err := cleanupDirectory(w.Mirror); err != nil {
		return nil, err
	}
	info, err := os.Lstat(filepath.Join(tree, ".git"))
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("復旧元の管理ファイルを確認できません")
	}
	common, err := c.checked(ctx, tree, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || common != w.Mirror {
		return nil, errors.New("復旧元の管理領域が一致しません")
	}
	top, err := c.checked(ctx, tree, "rev-parse", "--show-toplevel")
	if err != nil || top != tree {
		return nil, errors.New("復旧元の配置が一致しません")
	}
	registered, err := c.checked(ctx, c.Root, "--git-dir", w.Mirror, "worktree", "list", "--porcelain", "-z")
	if err != nil || !strings.Contains("\x00"+registered+"\x00", "\x00worktree "+tree+"\x00") {
		return nil, errors.New("復旧元の登録を確認できません")
	}
	current, err := c.checked(ctx, tree, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || current != branch {
		return nil, errors.New("復旧元の枝が一致しません")
	}
	actual, err := w.Head(ctx)
	if err != nil || actual != head {
		return nil, errors.New("復旧元のheadが一致しません")
	}
	unmerged, err := c.Local(ctx, tree, 5*time.Minute, "ls-files", "--unmerged", "-z")
	if err != nil || unmerged.Code != 0 || unmerged.Out != "" {
		return nil, errors.New("復旧元に未解決の競合があります")
	}
	for _, ref := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD"} {
		out, err := c.Local(ctx, tree, 5*time.Minute, "rev-parse", "--verify", "--quiet", ref)
		if err != nil || out.Code != 1 {
			return nil, errors.New("復旧元のGit操作が完了していません")
		}
	}
	for _, args := range [][]string{{"status", "--porcelain", "-z", "--untracked-files=all"}, {"diff", "--binary", "--no-ext-diff"}, {"diff", "--cached", "--binary", "--no-ext-diff"}, {"ls-files", "--others", "--exclude-standard", "-z"}} {
		out, err := c.Local(ctx, tree, 5*time.Minute, args...)
		if err != nil || out.Code != 0 {
			return nil, errors.New("復旧元の変更を確認できません")
		}
		if args[0] == "ls-files" {
			if err := verifyRecoveryUntracked(ctx, tree, out.Out); err != nil {
				return nil, err
			}
		}
	}
	return w, nil
}

func verifyRecoveryUntracked(ctx context.Context, tree, paths string) error {
	root, err := os.OpenRoot(tree)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range strings.Split(paths, "\x00") {
		if name == "" {
			continue
		}
		clean := filepath.Clean(name)
		if filepath.IsAbs(name) || clean == ".." || strings.HasPrefix(clean, "../") || clean == "." {
			return errors.New("復旧元の変更パスが不正です")
		}
		path := filepath.Join(tree, name)
		if err := cleanupDirectory(filepath.Dir(path)); err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("復旧元の未追跡ファイルを確認できません")
		}
		file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		opened, statErr := file.Stat()
		if statErr != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
			file.Close()
			return errors.New("復旧元の未追跡ファイルが変わりました")
		}
		readErr := readRecoveryFile(ctx, file)
		after, statErr := file.Stat()
		closeErr := file.Close()
		if readErr != nil || statErr != nil || after.Size() != opened.Size() || !after.ModTime().Equal(opened.ModTime()) || closeErr != nil {
			return errors.New("復旧元の未追跡ファイルを読み取れません")
		}
	}
	return nil
}

func readRecoveryFile(ctx context.Context, file *os.File) error {
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := file.Read(buf)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// OpenRecovery opens only the deterministic job/epoch location, without using
// or moving the old local branch. Existing trees must already be registered.
func OpenRecovery(ctx context.Context, c Config, repo, base, branch string, id int64, generation int, epoch int64, head string, create bool, fence func(context.Context) error) (*Workspace, error) {
	if !filepath.IsAbs(c.Root) || !gitea.ValidRepo(repo) || id < 1 || generation < 0 || epoch < 1 || !ValidSHA(head) || !ValidBranchShape(branch) || !strings.HasPrefix(branch, "codex/") {
		return nil, errors.New("復旧先の指定が不正です")
	}
	lock := repositoryLock(c.Root + "/" + repo)
	lock.Lock()
	defer lock.Unlock()
	w := &Workspace{Config: c, Repo: repo, Default: base, Branch: branch, Tree: RecoveryTree(c, repo, id, generation, epoch), Mirror: filepath.Join(c.Root, "control", "repos", strings.ReplaceAll(repo, "/", "__")+".git")}
	if err := cleanupDirectory(w.Mirror); err != nil {
		return nil, err
	}
	if err := w.fetch(ctx); err != nil {
		return nil, err
	}
	if create {
		if _, err := os.Lstat(w.Tree); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("復旧先が既に存在します")
		}
		if fence == nil {
			return nil, errors.New("leaseを確認できません")
		}
		if err := fence(ctx); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := c.checked(ctx, c.Root, "--git-dir", w.Mirror, "worktree", "add", "--detach", w.Tree, head); err != nil {
			return nil, err
		}
	} else {
		if err := cleanupDirectory(w.Tree); err != nil {
			return nil, err
		}
	}
	common, err := c.checked(ctx, w.Tree, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || common != w.Mirror {
		return nil, errors.New("復旧先の管理領域が一致しません")
	}
	registered, err := c.checked(ctx, c.Root, "--git-dir", w.Mirror, "worktree", "list", "--porcelain", "-z")
	if err != nil || !strings.Contains("\x00"+registered+"\x00", "\x00worktree "+w.Tree+"\x00") {
		return nil, errors.New("復旧先の登録を確認できません")
	}
	branchName, err := c.checked(ctx, w.Tree, "branch", "--show-current")
	if err != nil || branchName != "" {
		return nil, errors.New("復旧先の枝が一致しません")
	}
	actual, err := w.Head(ctx)
	if err != nil || !ValidSHA(actual) {
		return nil, errors.New("復旧先のheadを確認できません")
	}
	if create && actual != head {
		return nil, errors.New("復旧先のheadが一致しません")
	}
	if !create {
		out, err := c.Run(ctx, w.Tree, "merge-base", "--is-ancestor", head, actual)
		if err != nil || out.Code != 0 && out.Code != 1 {
			return nil, errors.New("復旧先のheadを照合できません")
		}
		if out.Code == 1 {
			return nil, ErrRecoveryHeadMismatch
		}
	}
	if err := validateWorkspaceFiles(ctx, w); err != nil {
		return nil, err
	}
	return w, nil
}
