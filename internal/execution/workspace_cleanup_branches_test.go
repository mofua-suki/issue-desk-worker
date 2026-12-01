package execution

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"issue-desk-worker/internal/journal"
)

func branchFixture(t *testing.T) (*WorkspaceCleaner, string, func(...string) string) {
	t.Helper()
	c, _ := cleanupFixture(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"default_branch":"codex/default"}`) })
	root := c.Executor.Config.RuntimeDir
	c.Executor.Config.Git = "git"
	mirror := filepath.Join(root, "control", "repos", "owner__project.git")
	if err := os.MkdirAll(filepath.Dir(mirror), 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	origin := filepath.Join(root, "origin.git")
	git("init", "--bare", origin)
	git("init", "--bare", mirror)
	tree := git("--git-dir", origin, "mktree")
	head := git("--git-dir", origin, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit-tree", tree, "-m", "base")
	git("--git-dir", origin, "update-ref", "refs/heads/main", head)
	git("--git-dir", mirror, "fetch", origin, "+refs/heads/*:refs/remotes/origin/*")
	return c, mirror, git
}

func TestCleanupLocalBranches(t *testing.T) {
	c, mirror, git := branchFixture(t)
	root := c.Executor.Config.RuntimeDir
	head := git("--git-dir", mirror, "rev-parse", "refs/remotes/origin/main")
	names := []string{"codex/delete", "codex/tree", "codex/active", "codex/unreachable", "codex/default", "codex/base", "other/keep"}
	for _, name := range names {
		git("--git-dir", mirror, "update-ref", "refs/heads/"+name, head)
	}
	empty := git("--git-dir", mirror, "mktree")
	unique := git("--git-dir", mirror, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit-tree", empty, "-m", "private")
	git("--git-dir", mirror, "update-ref", "refs/heads/codex/unreachable", unique)
	git("--git-dir", mirror, "worktree", "add", filepath.Join(root, "tree"), "codex/tree")
	if err := c.Executor.Store.Save(&journal.Record{ID: 1, Repo: "owner/project", Issue: 1, Stage: "implement", Branch: "codex/active", TargetBase: "codex/base"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		c.Cleanup(context.Background(), []string{"owner/project"})
	}
	refs := git("--git-dir", mirror, "for-each-ref", "--format=%(refname)", "refs/heads/")
	for _, name := range names {
		got := strings.Contains("\n"+refs+"\n", "\nrefs/heads/"+name+"\n")
		if got != (name != "codex/delete") {
			t.Errorf("branch %s exists=%v", name, got)
		}
	}
}

func TestCleanupLocalBranchesUnreadableRecords(t *testing.T) {
	c, mirror, git := branchFixture(t)
	root := c.Executor.Config.RuntimeDir
	head := git("--git-dir", mirror, "rev-parse", "refs/remotes/origin/main")
	for _, name := range []string{"codex/a", "codex/b"} {
		git("--git-dir", mirror, "update-ref", "refs/heads/"+name, head)
	}
	if err := os.WriteFile(filepath.Join(root, "state", "job-42.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	c.Cleanup(context.Background(), []string{"owner/project"})
	refs := git("--git-dir", mirror, "for-each-ref", "--format=%(refname)", "refs/heads/")
	for _, name := range []string{"codex/a", "codex/b"} {
		if !strings.Contains(refs, fmt.Sprintf("refs/heads/%s", name)) {
			t.Errorf("lost %s", name)
		}
	}
}

func TestCleanupLocalBranchesDetachedWorktree(t *testing.T) {
	c, mirror, git := branchFixture(t)
	root := c.Executor.Config.RuntimeDir
	head := git("--git-dir", mirror, "rev-parse", "refs/remotes/origin/main")
	tree := git("--git-dir", mirror, "mktree")
	other := git("--git-dir", mirror, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit-tree", tree, "-p", head, "-m", "other")
	git("--git-dir", mirror, "update-ref", "refs/remotes/origin/main", other)
	git("--git-dir", mirror, "update-ref", "refs/heads/codex/held", head)
	git("--git-dir", mirror, "update-ref", "refs/heads/codex/delete", other)
	detached := filepath.Join(root, "workspaces", "owner__project", "request-123-aabbccdd-merge-detached")
	git("--git-dir", mirror, "worktree", "add", "--detach", detached, head)
	c.Cleanup(context.Background(), []string{"owner/project"})
	refs := git("--git-dir", mirror, "for-each-ref", "--format=%(refname)", "refs/heads/")
	if !strings.Contains(refs, "refs/heads/codex/held") || strings.Contains(refs, "refs/heads/codex/delete") {
		t.Fatalf("incorrect branches while detached worktree exists: %s", refs)
	}
	git("--git-dir", mirror, "worktree", "remove", detached)
	c.Cleanup(context.Background(), []string{"owner/project"})
	refs = git("--git-dir", mirror, "for-each-ref", "--format=%(refname)", "refs/heads/")
	if strings.Contains(refs, "refs/heads/codex/held") {
		t.Fatalf("branch retained after worktree removal: %s", refs)
	}
}
