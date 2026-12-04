package gitwork

import (
	"context"
	"crypto/rand"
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
	"syscall"
	"testing"
	"time"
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
			recoverable := mode == "recoverable"
			c, mirror, tree := cleanupTestWorkspace(t)
			remote := t.TempDir()
			cleanupTestGit(t, remote, "init", "--bare", ".")
			head := strings.TrimSpace(cleanupTestGit(t, c.Root, "--git-dir", mirror, "rev-parse", "refs/heads/codex/job-1"))
			if mode != "unrecoverable" {
				cleanupTestGit(t, c.Root, "--git-dir", mirror, "push", remote, head+":refs/heads/main")
			}
			if mode == "unrecoverable" {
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
			if recoverable {
				if err != nil {
					t.Fatalf("repair: %v", err)
				}
				valid, e := validLooseObject(context.Background(), path, head)
				if e != nil || !valid {
					t.Fatalf("repaired object: %v", e)
				}
				after := mirrorSnapshot(t, mirror, tree)
				for name, value := range before {
					if strings.HasPrefix(name, filepath.Join(mirror, "objects")+string(os.PathSeparator)) && name != path && after[name] != value {
						t.Fatalf("other object changed: %s", name)
					}
					if strings.HasPrefix(name, tree+string(os.PathSeparator)) && after[name] != value {
						t.Fatalf("worktree changed: %s", name)
					}
				}
				if got := strings.TrimSpace(cleanupTestGit(t, c.Root, "--git-dir", mirror, "rev-parse", "refs/heads/codex/job-1")); got != head {
					t.Fatalf("local branch: %s", got)
				}
			} else {
				var recovery *MirrorRecoveryRequired
				if mode == "missing" && (!errors.As(err, &recovery) || !reflect.DeepEqual(recovery.Objects, []string{head})) {
					t.Fatalf("missing: %v", err)
				}
				if mode != "missing" && !errors.Is(err, ErrMirrorCorrupt) {
					t.Fatalf("unrecoverable: %v", err)
				}
				if after := mirrorSnapshot(t, mirror, tree); !reflect.DeepEqual(before, after) {
					t.Fatal("mirror or worktree changed")
				}
			}
			dirs, err := filepath.Glob(filepath.Join(filepath.Dir(mirror), ".mirror-inspect-*"))
			if err != nil || len(dirs) != 0 {
				t.Fatalf("temporary directory remains: %v %v", dirs, err)
			}
		})
	}
}

func TestMirrorRepairInterruptedBeforeJournal(t *testing.T) {
	if len(os.Args) >= 5 && os.Args[len(os.Args)-4] == "repair-child" {
		args := os.Args[len(os.Args)-3:]
		w := &Workspace{Config: Config{Root: args[0], Git: args[2]}, Repo: "owner/project", Mirror: args[1]}
		if err := w.Fetch(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	c, mirror, tree := cleanupTestWorkspace(t)
	contents := make([]byte, 8<<20)
	if _, err := rand.Read(contents); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "large"), contents, 0600); err != nil {
		t.Fatal(err)
	}
	cleanupTestGit(t, tree, "add", "large")
	cleanupTestGit(t, tree, "-c", "user.name=T", "-c", "user.email=t@e", "commit", "-m", "large")
	id := strings.TrimSpace(cleanupTestGit(t, tree, "rev-parse", "HEAD:large"))
	remote := t.TempDir()
	cleanupTestGit(t, remote, "init", "--bare", ".")
	cleanupTestGit(t, tree, "push", remote, "HEAD:refs/heads/main")
	backend := strings.TrimSpace(cleanupTestGit(t, tree, "--exec-path"))
	server := httptest.NewServer(&cgi.Handler{Path: filepath.Join(backend, "git-http-backend"), Env: []string{"GIT_PROJECT_ROOT=" + remote, "GIT_HTTP_EXPORT_ALL=1"}})
	defer server.Close()
	cleanupTestGit(t, c.Root, "--git-dir", mirror, "remote", "add", "origin", server.URL+"/")
	object := filepath.Join(mirror, "objects", id[:2], id[2:])
	if err := os.Chmod(object, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(object, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "untracked"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	before := mirrorSnapshot(t, mirror, tree)
	otherStage := filepath.Join(filepath.Dir(mirror), "another.git.repair-stage")
	if err := os.Mkdir(otherStage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherStage, "in-progress"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(c.Root, "staged")
	wrapper := filepath.Join(c.Root, "git-wrapper")
	script := "#!/bin/sh\ncase \" $* \" in *' cat-file --batch '*) /usr/bin/git \"$@\" | head -c 4096; touch " + shellQuote(marker) + "; exec sleep 300;; esac\nexec /usr/bin/git \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestMirrorRepairInterruptedBeforeJournal$", "--", "repair-child", c.Root, mirror, wrapper)
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	defer func() { _ = syscall.Kill(-child.Process.Pid, syscall.SIGKILL) }()
	deadline := time.NewTimer(5 * time.Minute)
	defer deadline.Stop()
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("repair exited before staging: %v", err)
		case <-deadline.C:
			t.Fatal("repair did not reach staging")
		case <-time.After(20 * time.Millisecond):
		}
	}
	stage := mirror + ".repair-stage"
	if _, err := os.Stat(filepath.Join(stage, "new-"+id)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(mirror + ".repair-journal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal already exists: %v", err)
	}
	if err := syscall.Kill(-child.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-done
	if err := (&Workspace{Config: c, Repo: "owner/project", Mirror: mirror}).Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging remains: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(otherStage, "in-progress")); err != nil || string(data) != "keep" {
		t.Fatalf("other mirror's staging changed: %v", err)
	}
	valid, err := validLooseObject(context.Background(), object, id)
	if err != nil || !valid {
		t.Fatalf("object not repaired: %v", err)
	}
	after := mirrorSnapshot(t, mirror, tree)
	for name, value := range before {
		if name != object && (strings.HasPrefix(name, filepath.Join(mirror, "objects")+string(os.PathSeparator)) || name == tree || strings.HasPrefix(name, tree+string(os.PathSeparator))) && after[name] != value {
			t.Fatalf("preserved data changed: %s", name)
		}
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

func TestMirrorInterruptedRepairRestoresAndRetries(t *testing.T) {
	c, mirror, tree := cleanupTestWorkspace(t)
	remote := t.TempDir()
	cleanupTestGit(t, remote, "init", "--bare", ".")
	head := strings.TrimSpace(cleanupTestGit(t, c.Root, "--git-dir", mirror, "rev-parse", "refs/heads/codex/job-1"))
	treeID := strings.TrimSpace(cleanupTestGit(t, c.Root, "--git-dir", mirror, "rev-parse", head+"^{tree}"))
	cleanupTestGit(t, c.Root, "--git-dir", mirror, "push", remote, head+":refs/heads/main")
	backend := strings.TrimSpace(cleanupTestGit(t, tree, "--exec-path"))
	server := httptest.NewServer(&cgi.Handler{Path: filepath.Join(backend, "git-http-backend"), Env: []string{"GIT_PROJECT_ROOT=" + remote, "GIT_HTTP_EXPORT_ALL=1"}})
	defer server.Close()
	cleanupTestGit(t, c.Root, "--git-dir", mirror, "remote", "add", "origin", server.URL+"/")
	for _, id := range []string{head, treeID} {
		p := filepath.Join(mirror, "objects", id[:2], id[2:])
		if err := os.Chmod(p, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("broken"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	before := mirrorSnapshot(t, mirror, tree)
	interrupted := errors.New("interrupted")
	_, err := inspectMirror(context.Background(), c, mirror, "", func(copy string, ids []string) error {
		if len(ids) != 2 {
			t.Fatalf("objects: %v", ids)
		}
		return repairMirror(context.Background(), c, mirror, copy, ids, func(int) error { return interrupted })
	})
	if !errors.Is(err, interrupted) {
		t.Fatalf("interruption: %v", err)
	}
	w := &Workspace{Config: c, Repo: "owner/project", Mirror: mirror}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err = w.Fetch(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("restart: %v", err)
	}
	if after := mirrorSnapshot(t, mirror, tree); !reflect.DeepEqual(before, after) {
		t.Fatal("rollback did not restore mirror and worktree")
	}
	if err = w.Fetch(context.Background()); err != nil {
		t.Fatalf("retry: %v", err)
	}
	after := mirrorSnapshot(t, mirror, tree)
	changed := map[string]bool{}
	for _, id := range []string{head, treeID} {
		changed[filepath.Join(mirror, "objects", id[:2], id[2:])] = true
	}
	for name, value := range before {
		if !changed[name] && (strings.HasPrefix(name, filepath.Join(mirror, "objects")+string(os.PathSeparator)) || strings.HasPrefix(name, filepath.Join(mirror, "refs", "heads")+string(os.PathSeparator)) || strings.HasPrefix(name, tree+string(os.PathSeparator)) || strings.HasPrefix(name, filepath.Join(mirror, "worktrees")+string(os.PathSeparator))) && after[name] != value {
			t.Fatalf("retry changed preserved state: %s", name)
		}
	}
	for _, id := range []string{head, treeID} {
		p := filepath.Join(mirror, "objects", id[:2], id[2:])
		valid, e := validLooseObject(context.Background(), p, id)
		if e != nil || !valid {
			t.Fatalf("object %s: %v", id, e)
		}
	}
}
func TestMirrorCorruptPackPreservesWork(t *testing.T) {
	for _, mode := range []string{"recoverable", "private object", "unreachable object", "bad index", "missing index"} {
		t.Run(mode, func(t *testing.T) {
			c, mirror, tree, head := mirrorWithRemote(t)
			cleanupTestGit(t, c.Root, "--git-dir", mirror, "tag", "local-only", head)
			if mode == "private object" || mode == "unreachable object" {
				if err := os.WriteFile(filepath.Join(tree, "private"), []byte("unpublished object"), 0600); err != nil {
					t.Fatal(err)
				}
				cleanupTestGit(t, tree, "add", "private")
				cleanupTestGit(t, tree, "-c", "user.name=T", "-c", "user.email=t@e", "commit", "-m", "private")
				cleanupTestGit(t, tree, "push", mirror, "HEAD:refs/heads/private")
				if mode == "unreachable object" {
					cleanupTestGit(t, tree, "reset", "--hard", head)
				}
			}
			if err := os.WriteFile(filepath.Join(tree, "untracked"), []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			cleanupTestGit(t, c.Root, "--git-dir", mirror, "repack", "-ad")
			if mode == "unreachable object" {
				cleanupTestGit(t, c.Root, "--git-dir", mirror, "update-ref", "-d", "refs/heads/private")
			}
			packs, err := filepath.Glob(filepath.Join(mirror, "objects", "pack", "*.pack"))
			if err != nil || len(packs) != 1 {
				t.Fatalf("expected one pack, got %v: %v", packs, err)
			}
			stem := strings.TrimSuffix(packs[0], ".pack")
			want := map[string]bool{}
			for _, line := range strings.Split(cleanupTestGit(t, c.Root, "verify-pack", "-v", stem+".idx"), "\n") {
				id, _, _ := strings.Cut(line, " ")
				if sha.MatchString(id) {
					want[id] = true
				}
			}
			if !want[head] || len(want) < 2 {
				t.Fatalf("fixture did not pack the public commit and its tree: %v", want)
			}
			for _, path := range []string{packs[0], stem + ".idx"} {
				if strings.HasSuffix(path, ".idx") && mode != "bad index" {
					continue
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				data[len(data)/2] ^= 0xff
				if err := os.Chmod(path, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "missing index" {
				if err := os.Remove(stem + ".idx"); err != nil {
					t.Fatal(err)
				}
			}
			before := mirrorSnapshot(t, mirror, tree)
			w := &Workspace{Config: c, Repo: "owner/project", Mirror: mirror}
			err = w.Fetch(context.Background())
			if mode == "recoverable" {
				var recovery *MirrorRecoveryRequired
				if !errors.As(err, &recovery) {
					t.Fatalf("wanted recoverable pack, got %v", err)
				}
				if !reflect.DeepEqual(recovery.Packs, []string{filepath.Base(stem)}) {
					t.Fatalf("identified wrong pack: %v", recovery.Packs)
				}
				got := map[string]bool{}
				for _, id := range recovery.Objects {
					got[id] = true
				}
				if !reflect.DeepEqual(got, want) || len(recovery.Objects) != len(want) {
					t.Fatalf("recovered objects: %v, wanted %v", recovery.Objects, want)
				}
			} else if !errors.Is(err, ErrMirrorCorrupt) {
				t.Fatalf("wanted terminal corruption, got %v", err)
			}
			if after := mirrorSnapshot(t, mirror, tree); !reflect.DeepEqual(before, after) {
				t.Fatal("mirror or worktree changed during pack identification")
			}
		})
	}
}
