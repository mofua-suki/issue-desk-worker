package gitwork

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"issue-desk-worker/internal/gitea"
)

// CleanupLocalBranches examines a bounded page while holding the repository lock.
// eligible is called immediately before each deletion under the same lock.
func CleanupLocalBranches(ctx context.Context, c Config, repo, cursor string, limit int, eligible func(string) (bool, error), kept func(string)) (string, error) {
	if !filepath.IsAbs(c.Root) || !gitea.ValidRepo(repo) || eligible == nil {
		return cursor, errors.New("invalid cleanup target")
	}
	mirror := filepath.Join(c.Root, "control", "repos", strings.ReplaceAll(repo, "/", "__")+".git")
	if err := cleanupDirectory(mirror); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return cursor, err
	}
	lock := repositoryLock(c.Root + "/" + repo)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !lock.TryLock() {
		select {
		case <-ctx.Done():
			return cursor, ctx.Err()
		case <-ticker.C:
		}
	}
	defer lock.Unlock()
	run := func(args ...string) (string, error) {
		return cleanupGit(ctx, c, c.Root, workspaceCleanupGitTimeout, append([]string{"--git-dir", mirror}, args...)...)
	}
	refs, err := run("for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/codex/")
	if err != nil {
		return cursor, err
	}
	trees, err := run("worktree", "list", "--porcelain", "-z")
	if err != nil {
		return cursor, err
	}
	used := map[string]bool{}
	detachedHeads := map[string]bool{}
	for _, entry := range strings.Split(trees, "\x00\x00") {
		var head string
		detached := false
		for _, field := range strings.Split(entry, "\x00") {
			switch {
			case strings.HasPrefix(field, "branch refs/heads/"):
				used[strings.TrimPrefix(field, "branch refs/heads/")] = true
			case strings.HasPrefix(field, "HEAD "):
				head = strings.TrimPrefix(field, "HEAD ")
			case field == "detached":
				detached = true
			}
		}
		// Detached request and merge trees have no branch field. Preserve a
		// local branch at their current commit while those trees exist.
		if detached && head != "" {
			detachedHeads[head] = true
		}
	}
	lines := strings.Split(strings.TrimSpace(refs), "\n")
	scanned := 0
	next := ""
	for _, line := range lines {
		parts := strings.Fields(line)
		if len(parts) != 2 || parts[0] <= cursor {
			continue
		}
		if ctx.Err() != nil {
			return next, ctx.Err()
		}
		if scanned >= limit {
			return next, nil
		}
		scanned++
		next = parts[0]
		branch := strings.TrimPrefix(parts[0], "refs/heads/")
		if used[branch] || detachedHeads[parts[1]] {
			continue
		}
		ok, err := eligible(branch)
		if err != nil {
			return next, err
		}
		if !ok {
			continue
		}
		reachable, err := run("for-each-ref", "--format=%(refname)", "--contains", parts[1], "refs/remotes/origin/")
		if err != nil {
			return next, err
		}
		if strings.TrimSpace(reachable) == "" {
			kept(branch)
			continue
		}
		if ctx.Err() != nil {
			return next, ctx.Err()
		}
		if _, err = run("update-ref", "-d", parts[0], parts[1]); err != nil {
			return next, err
		}
	}
	return "", nil
}

const workspaceCleanupGitTimeout = 5 * time.Second
