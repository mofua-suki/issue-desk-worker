package gitwork

import (
	"context"
	"errors"
	"fmt"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// mirrorWithRemote returns a deployed-layout mirror whose origin is a real HTTP
// remote holding the mirror's initial commit.
func mirrorWithRemote(t *testing.T) (c Config, mirror, tree, head string) {
	t.Helper()
	c, mirror, tree = cleanupTestWorkspace(t)
	remote := t.TempDir()
	cleanupTestGit(t, remote, "init", "--bare", ".")
	head = strings.TrimSpace(cleanupTestGit(t, c.Root, "--git-dir", mirror, "rev-parse", "refs/heads/codex/job-1"))
	cleanupTestGit(t, c.Root, "--git-dir", mirror, "push", remote, head+":refs/heads/main")
	backend := strings.TrimSpace(cleanupTestGit(t, tree, "--exec-path"))
	server := httptest.NewServer(&cgi.Handler{Path: filepath.Join(backend, "git-http-backend"), Env: []string{"GIT_PROJECT_ROOT=" + remote, "GIT_HTTP_EXPORT_ALL=1"}})
	t.Cleanup(server.Close)
	cleanupTestGit(t, c.Root, "--git-dir", mirror, "remote", "add", "origin", server.URL+"/")
	return c, mirror, tree, head
}

// plainGit runs git for a goroutine that cannot call t.Fatal.
func plainGit(dir, stdin string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %v: %w %s", args, err, out)
	}
	return nil
}

// retryGitRace repeats a writer command that lost to the simulated gc pruning an
// emptied objects/xx directory; Git itself does not retry that window.
func retryGitRace(dir string, input string, args ...string) error {
	var err error
	for i := 0; i < 20; i++ {
		if err = plainGit(dir, input, args...); err == nil || !strings.Contains(err.Error(), "unable to create temporary file") {
			return err
		}
	}
	return err
}

func TestMirrorFetchConcurrentWriters(t *testing.T) {
	c, mirror, tree, _ := mirrorWithRemote(t)
	trees := []string{tree}
	for i := 2; i <= 4; i++ {
		dir := filepath.Join(filepath.Dir(tree), fmt.Sprintf("job-%d", i))
		cleanupTestGit(t, c.Root, "--git-dir", mirror, "worktree", "add", "-b", fmt.Sprintf("codex/job-%d", i), dir, "codex/job-1")
		trees = append(trees, dir)
	}
	const rounds = 12
	errs := make(chan error, 16)
	var writers sync.WaitGroup
	for n, dir := range trees {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := 0; i < rounds; i++ {
				name := fmt.Sprintf("file-%d-%d", n, i)
				if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0600); err != nil {
					errs <- err
					return
				}
				for _, args := range [][]string{{"add", "-A"}, {"-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", name}} {
					if err := retryGitRace(dir, "", args...); err != nil {
						errs <- err
						return
					}
				}
			}
		}()
	}
	// What an automatic gc does: repack and prune loose objects while others write.
	writers.Add(1)
	go func() {
		defer writers.Done()
		for i := 0; i < rounds; i++ {
			if err := plainGit(c.Root, "", "--git-dir", mirror, "repack", "-d", "-q"); err != nil {
				errs <- err
				return
			}
		}
	}()
	// Loose objects arrive, with the temporary file Git leaves while storing one.
	writers.Add(1)
	go func() {
		defer writers.Done()
		for i := 0; i < rounds*2; i++ {
			if err := retryGitRace(c.Root, fmt.Sprintf("loose %d", i), "--git-dir", mirror, "hash-object", "-w", "--stdin"); err != nil {
				errs <- err
				return
			}
			tmp := filepath.Join(mirror, "objects", "ee", fmt.Sprintf("tmp_obj_%d", i))
			if os.MkdirAll(filepath.Dir(tmp), 0700) == nil && os.WriteFile(tmp, []byte("partial"), 0600) == nil {
				_ = os.Remove(tmp)
			}
		}
	}()
	done := make(chan struct{})
	go func() { writers.Wait(); close(done) }()
	w := &Workspace{Config: c, Repo: "owner/project", Mirror: mirror}
	corrupt := 0
	for fetches := 0; ; fetches++ {
		err := w.Fetch(context.Background())
		if errors.Is(err, ErrMirrorCorrupt) || IsMirrorTerminal(err) {
			corrupt++
			t.Errorf("fetch %d: %v", fetches, err)
		} else if err != nil && !errors.Is(err, ErrMirrorUnidentified) {
			t.Fatalf("fetch %d: %v", fetches, err)
		}
		finished := false
		select {
		case <-done:
			finished = true
		default:
		}
		if finished && fetches >= 3 {
			break
		}
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if corrupt != 0 {
		t.Fatalf("ErrMirrorCorrupt %d times", corrupt)
	}
	if err := w.Fetch(context.Background()); err != nil {
		t.Fatalf("settled mirror: %v", err)
	}
}

func TestMirrorFetchKeepsTemporaryObject(t *testing.T) {
	for _, mode := range []string{"sound", "repaired"} {
		t.Run(mode, func(t *testing.T) {
			c, mirror, _, head := mirrorWithRemote(t)
			tmp := filepath.Join(mirror, "objects", "ab", "tmp_obj_aBcDeF")
			if err := os.MkdirAll(filepath.Dir(tmp), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(tmp, []byte("in flight"), 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "repaired" {
				// A damaged object forces the inspection, which meets the temporary file.
				path := filepath.Join(mirror, "objects", head[:2], head[2:])
				if err := os.Chmod(path, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := (&Workspace{Config: c, Repo: "owner/project", Mirror: mirror}).Fetch(context.Background()); err != nil {
				t.Fatalf("fetch: %v", err)
			}
			if data, err := os.ReadFile(tmp); err != nil || string(data) != "in flight" {
				t.Fatalf("temporary object not kept: %q %v", data, err)
			}
		})
	}
}

func TestMirrorFetchKeepsTemporaryRepackIndex(t *testing.T) {
	c, mirror, _, _ := mirrorWithRemote(t)
	c.Git = fsckFailingGit(t, c.Root, 1)
	index := filepath.Join(mirror, "objects", "pack", ".tmp-123-pack-"+strings.Repeat("a", 40)+".idx")
	if err := os.WriteFile(index, []byte("repack in progress"), 0600); err != nil {
		t.Fatal(err)
	}
	w := &Workspace{Config: c, Repo: "owner/project", Mirror: mirror}
	if err := w.Fetch(t.Context()); err != nil {
		t.Fatalf("fetch with a temporary repack index: %v", err)
	}
	if data, err := os.ReadFile(index); err != nil || string(data) != "repack in progress" {
		t.Fatalf("temporary repack index was changed: %q %v", data, err)
	}
}

// fsckFailingGit fails fsck of the mirror itself (not of the inspection copy) for
// the first limit calls, with a stderr that names no object and ends in a secret.
func fsckFailingGit(t *testing.T, dir string, limit int) (wrapper string) {
	t.Helper()
	wrapper = filepath.Join(dir, "fsck-git")
	script := fmt.Sprintf("#!/bin/sh\ncase \" $* \" in *' fsck '*) case \"$*\" in *mirror-inspect*) ;; *)\necho x >> \"$0.fsck\"\nif [ \"$(wc -l < \"$0.fsck\")\" -le %d ]; then\n i=0; while [ $i -lt 40 ]; do echo 'error: unexplained padding padding padding'; i=$((i+1)); done >&2\n echo 'error: unexplained failure https://user:hunter2@example.invalid/o/r.git token=s3cret' >&2; exit 1\nfi;; esac;; esac\nexec /usr/bin/git \"$@\"\n", limit)
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

func mirrorFsckCalls(t *testing.T, wrapper string) int {
	t.Helper()
	data, err := os.ReadFile(wrapper + ".fsck")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func TestMirrorUnidentifiedFailureIsRetryable(t *testing.T) {
	c, mirror, _, _ := mirrorWithRemote(t)
	c.Git = fsckFailingGit(t, c.Root, 1000)
	c.RedactStderr = func(s string) string { return strings.ReplaceAll(s, "s3cret", "[redacted]") }
	err := (&Workspace{Config: c, Repo: "owner/project", Mirror: mirror}).Fetch(context.Background())
	var failure *MirrorFailure
	if !errors.Is(err, ErrMirrorUnidentified) || IsMirrorTerminal(err) || errors.Is(err, ErrMirrorCorrupt) || !errors.As(err, &failure) {
		t.Fatalf("expected a retryable failure: %v", err)
	}
	if failure.Stage != mirrorStageUnidentified || !strings.Contains(failure.Tail, "unexplained failure") || len(failure.Tail) > gitStderrTailLimit+len("…") {
		t.Fatalf("stage or tail: %+v", failure)
	}
	if text := err.Error(); strings.Contains(text, "hunter2") || strings.Contains(text, "s3cret") || strings.Contains(text, "deploy") || strings.Contains(text, "example.invalid") {
		t.Fatalf("secret in diagnostic: %s", text)
	}
	// First check, then two inspections each followed by a check under the lock.
	if calls := mirrorFsckCalls(t, c.Git); calls != 1+2*mirrorRecheckLimit {
		t.Fatalf("mirror fsck ran %d times", calls)
	}
}

func TestMirrorUnidentifiedFailureRecoversWhenSettled(t *testing.T) {
	c, mirror, _, _ := mirrorWithRemote(t)
	// Only the first fsck fails, as when a concurrent writer finishes meanwhile.
	c.Git = fsckFailingGit(t, c.Root, 1)
	if err := (&Workspace{Config: c, Repo: "owner/project", Mirror: mirror}).Fetch(context.Background()); err != nil {
		t.Fatalf("fetch after the writer settled: %v", err)
	}
}

func TestMirrorNonObjectKeepsFirstFsckDiagnostic(t *testing.T) {
	c, mirror, _, _ := mirrorWithRemote(t)
	c.Git = fsckFailingGit(t, c.Root, 1)
	c.RedactStderr = func(s string) string { return strings.ReplaceAll(s, "s3cret", "[redacted]") }
	invalid := filepath.Join(mirror, "objects", "pack", "invalid-entry")
	if err := os.Mkdir(invalid, 0700); err != nil {
		t.Fatal(err)
	}
	w := &Workspace{Config: c, Repo: "owner/project", Mirror: mirror}
	err := w.Fetch(context.Background())
	var failure *MirrorFailure
	if !errors.Is(err, ErrMirrorCorrupt) || !errors.As(err, &failure) || failure.Stage != mirrorStageNonObject {
		t.Fatalf("expected a non-object mirror diagnostic: %v", err)
	}
	if !strings.Contains(failure.Tail, "unexplained failure") || len(failure.Tail) > gitStderrTailLimit+len("…") {
		t.Fatalf("first fsck diagnostic was not retained: %+v", failure)
	}
	for _, hidden := range []string{"hunter2", "s3cret", "example.invalid"} {
		if strings.Contains(err.Error(), hidden) {
			t.Fatalf("unredacted diagnostic: %s", err)
		}
	}
	if calls := mirrorFsckCalls(t, c.Git); calls != 2 {
		t.Fatalf("expected a failed first fsck and a clean second fsck, got %d calls", calls)
	}
}

func TestMirrorPersistentMissingReflogRemainsTerminal(t *testing.T) {
	c, mirror, _, head := mirrorWithRemote(t)
	log := filepath.Join(mirror, "logs", "refs", "heads", "codex", "job-1")
	if err := os.MkdirAll(filepath.Dir(log), 0700); err != nil {
		t.Fatal(err)
	}
	missing := strings.Repeat("c", 40)
	entry := fmt.Sprintf("%s %s Test <test@example.invalid> 1700000000 +0000\tmissing historical commit\n", missing, head)
	if err := os.WriteFile(log, []byte(entry), 0600); err != nil {
		t.Fatal(err)
	}

	err := (&Workspace{Config: c, Repo: "owner/project", Mirror: mirror}).Fetch(context.Background())
	if !IsMirrorTerminal(err) || errors.Is(err, ErrMirrorUnidentified) {
		t.Fatalf("persistently missing reflog object was treated as a race: %v", err)
	}
}

func TestMirrorDiagnosticRedactsCredentialAssignmentsAndHeaders(t *testing.T) {
	err := mirrorFailure(mirrorStageFirstFsck, "error: password='fixture secret phrase' Authorization: Basic b3Blbg==\nerror: api_key=api-fixture", ErrMirrorCorrupt)
	for _, value := range []string{"fixture secret phrase", "b3Blbg==", "api-fixture"} {
		if strings.Contains(err.Error(), value) {
			t.Fatalf("unredacted diagnostic: %s", err)
		}
	}
	if !strings.Contains(err.Error(), "[REDACTED]") || !errors.Is(err, ErrMirrorCorrupt) {
		t.Fatalf("missing sanitized diagnostic or failure cause: %v", err)
	}
}

func TestGitCallsDisableAutomaticMaintenance(t *testing.T) {
	c, mirror, tree := cleanupTestWorkspace(t)
	wrapper := filepath.Join(c.Root, "recording-git")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\necho \"$*\" >> \"$0.log\"\nexec /usr/bin/git \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	c.Git = wrapper
	if _, err := c.Run(context.Background(), c.Root, "--git-dir", mirror, "rev-parse", "HEAD"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Run(context.Background(), tree, "status", "--porcelain"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(wrapper + ".log")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "--git-dir "+mirror) {
		t.Fatalf("calls: %q", lines)
	}
	for _, line := range lines {
		for _, setting := range []string{"gc.auto=0", "gc.autoDetach=false", "maintenance.auto=false"} {
			if !strings.Contains(line, "-c "+setting) {
				t.Fatalf("%s missing in %q", setting, line)
			}
		}
	}
}
