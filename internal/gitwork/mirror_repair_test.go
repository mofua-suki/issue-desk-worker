package gitwork

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func mirrorSnapshot(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	result := map[string]string{}
	for _, root := range roots {
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			key := path
			if info.Mode().IsRegular() {
				b, e := os.ReadFile(path)
				if e != nil {
					return e
				}
				result[key] = fmt.Sprintf("%s:%x", info.Mode(), sha256.Sum256(b))
			} else {
				result[key] = info.Mode().String()
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func TestMirrorRecoveryPreservesWork(t *testing.T) {
	for _, mode := range []string{"recoverable", "missing", "unrecoverable"} {
		t.Run(mode, func(t *testing.T) {
			recoverable := mode != "unrecoverable"
			c, mirror, tree := cleanupTestWorkspace(t)
			remote := t.TempDir()
			cleanupTestGit(t, remote, "init", "--bare", ".")
			head := strings.TrimSpace(cleanupTestGit(t, c.Root, "--git-dir", mirror, "rev-parse", "refs/heads/codex/job-1"))
			if recoverable {
				cleanupTestGit(t, c.Root, "--git-dir", mirror, "push", remote, head+":refs/heads/main")
			}
			if !recoverable {
				empty := cleanupTestEmptyTree(t, c.Root, mirror)
				other := strings.TrimSpace(cleanupTestGit(t, c.Root, "--git-dir", mirror, "-c", "user.name=T", "-c", "user.email=t@e", "commit-tree", "-m", "remote", empty))
				cleanupTestGit(t, c.Root, "--git-dir", mirror, "push", remote, other+":refs/heads/main")
			}
			backend := strings.TrimSpace(cleanupTestGit(t, tree, "--exec-path"))
			server := httptest.NewServer(&cgi.Handler{Path: filepath.Join(backend, "git-http-backend"), Env: []string{"GIT_PROJECT_ROOT=" + remote, "GIT_HTTP_EXPORT_ALL=1"}})
			defer server.Close()
			cleanupTestGit(t, c.Root, "--git-dir", mirror, "remote", "add", "origin", server.URL+"/")
			if err := os.WriteFile(filepath.Join(tree, "untracked"), []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(mirror, "objects", head[:2], head[2:])
			if mode == "missing" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Chmod(path, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			before := mirrorSnapshot(t, mirror, tree)
			err := (&Workspace{Config: c, Repo: "owner/project", Mirror: mirror}).Fetch(context.Background())
			var recovery *MirrorRecoveryRequired
			if recoverable {
				if !errors.As(err, &recovery) || errors.Is(err, ErrMirrorCorrupt) || !reflect.DeepEqual(recovery.Objects, []string{head}) {
					t.Fatalf("recoverable: %v %#v", err, recovery)
				}
			} else if !errors.Is(err, ErrMirrorCorrupt) {
				t.Fatalf("unrecoverable: %v", err)
			}
			if after := mirrorSnapshot(t, mirror, tree); !reflect.DeepEqual(before, after) {
				t.Fatal("mirror or worktree changed")
			}
			dirs, err := filepath.Glob(filepath.Join(filepath.Dir(mirror), ".mirror-inspect-*"))
			if err != nil || len(dirs) != 0 {
				t.Fatalf("temporary directory remains: %v %v", dirs, err)
			}
		})
	}
}

func TestMirrorInspectionTransportFailure(t *testing.T) {
	for _, message := range []string{"connection refused", "unexpected disconnect", "early EOF"} {
		t.Run(message, func(t *testing.T) {
			c, mirror, tree := cleanupTestWorkspace(t)
			cleanupTestGit(t, c.Root, "--git-dir", mirror, "remote", "add", "origin", "https://example.invalid/project.git")
			head := strings.TrimSpace(cleanupTestGit(t, c.Root, "--git-dir", mirror, "rev-parse", "refs/heads/codex/job-1"))
			path := filepath.Join(mirror, "objects", head[:2], head[2:])
			if err := os.Chmod(path, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
				t.Fatal(err)
			}
			before := mirrorSnapshot(t, mirror, tree)
			wrapper := filepath.Join(c.Root, "git-wrapper")
			script := "#!/bin/sh\ncase \" $* \" in *' fetch '*) echo '" + message + "' >&2; exit 128;; esac\nexec /usr/bin/git \"$@\"\n"
			if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			c.Git = wrapper
			err := (&Workspace{Config: c, Repo: "owner/project", Mirror: mirror}).Fetch(context.Background())
			if err == nil || errors.Is(err, ErrMirrorCorrupt) || !strings.Contains(err.Error(), message) {
				t.Fatalf("transport error: %v", err)
			}
			if after := mirrorSnapshot(t, mirror, tree); !reflect.DeepEqual(before, after) {
				t.Fatal("mirror or worktree changed")
			}
			dirs, err := filepath.Glob(filepath.Join(filepath.Dir(mirror), ".mirror-inspect-*"))
			if err != nil || len(dirs) != 0 {
				t.Fatalf("temporary directory remains: %v %v", dirs, err)
			}
		})
	}
}

func TestMirrorMissingObjectInLocalTag(t *testing.T) {
	c, mirror, tree := cleanupTestWorkspace(t)
	remote := t.TempDir()
	cleanupTestGit(t, remote, "init", "--bare", ".")
	head := strings.TrimSpace(cleanupTestGit(t, c.Root, "--git-dir", mirror, "rev-parse", "refs/heads/codex/job-1"))
	cleanupTestGit(t, c.Root, "--git-dir", mirror, "push", remote, head+":refs/heads/main")
	backend := strings.TrimSpace(cleanupTestGit(t, tree, "--exec-path"))
	server := httptest.NewServer(&cgi.Handler{Path: filepath.Join(backend, "git-http-backend"), Env: []string{"GIT_PROJECT_ROOT=" + remote, "GIT_HTTP_EXPORT_ALL=1"}})
	defer server.Close()
	cleanupTestGit(t, c.Root, "--git-dir", mirror, "remote", "add", "origin", server.URL+"/")
	cmd := exec.Command("git", "--git-dir", mirror, "mktree", "--missing")
	cmd.Stdin = strings.NewReader("100644 blob 1111111111111111111111111111111111111111\tmissing\n")
	treeID, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	cleanupTestGit(t, c.Root, "--git-dir", mirror, "update-ref", "refs/tags/local", strings.TrimSpace(string(treeID)))
	before := mirrorSnapshot(t, mirror, tree)
	err = (&Workspace{Config: c, Repo: "owner/project", Mirror: mirror}).Fetch(context.Background())
	if !errors.Is(err, ErrMirrorCorrupt) {
		t.Fatalf("missing local tag object: %v", err)
	}
	if after := mirrorSnapshot(t, mirror, tree); !reflect.DeepEqual(before, after) {
		t.Fatal("mirror or worktree changed")
	}
}
