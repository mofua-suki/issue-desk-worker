package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"issue-desk-worker/internal/gitwork"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func corruptMirrorObject(t *testing.T, mirror, id string) string {
	t.Helper()
	path := filepath.Join(mirror, "objects", id[:2], id[2:])
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
func quarantineObjects(t *testing.T, root, id string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(root, "control", "quarantine", "owner__project", "*", id))
	if err != nil || len(matches) != 1 {
		t.Fatalf("quarantined object: %v %v", matches, err)
	}
}
func TestMirrorCorruptObjectRepairsAndFetches(t *testing.T) {
	f := newPipeline(t, "approve")
	w := continuationWorkspace(t, f)
	head := continuationCommit(t, f, w.Tree, "local.txt", "local")
	// An unreachable tree can refer to an object that is no longer present.
	cmdTree := exec.Command("git", "--git-dir", w.Mirror, "mktree", "--missing")
	cmdTree.Stdin = strings.NewReader("100644 blob 1111111111111111111111111111111111111111\tmissing.txt\n")
	if output, err := cmdTree.CombinedOutput(); err != nil {
		t.Fatalf("create unreachable tree: %v %s", err, output)
	}
	if err := os.WriteFile(filepath.Join(w.Tree, "dirty.txt"), []byte("dirty"), 0600); err != nil {
		t.Fatal(err)
	}
	id := f.git(f.root, "--git-dir", w.Mirror, "rev-parse", "refs/remotes/origin/main")
	path := corruptMirrorObject(t, w.Mirror, id)
	source := filepath.Join(f.root, "source")
	continuationCommit(t, f, source, "upstream.txt", "upstream")
	f.git(source, "push", f.bare, "main")
	upstream := f.git(source, "rev-parse", "HEAD")
	cmd := exec.Command("git", "--git-dir", w.Mirror, "fetch", "--prune", "origin")
	if output, err := cmd.CombinedOutput(); err == nil || !strings.Contains(strings.ToLower(string(output)), "object") {
		t.Fatalf("expected corrupt fetch: %v %s", err, output)
	}
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	if err := w.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	quarantineObjects(t, f.Executor.Config.RuntimeDir, id)
	if err := w.Fetch(context.Background()); err != nil {
		t.Fatalf("fetch with quarantine history: %v", err)
	}
	if got := f.git(w.Tree, "show", "HEAD:local.txt"); got != "local" {
		t.Fatalf("local branch content: %q", got)
	}
	if f.git(f.root, "--git-dir", w.Mirror, "rev-parse", "refs/remotes/origin/main") != upstream {
		t.Fatal("remote branch did not advance")
	}
	if f.git(w.Tree, "rev-parse", "HEAD") != head {
		t.Fatal("local commit changed")
	}
	data, err := os.ReadFile(filepath.Join(w.Tree, "dirty.txt"))
	if err != nil || string(data) != "dirty" {
		t.Fatalf("dirty file: %q %v", data, err)
	}
	if !strings.Contains(logs.String(), "quarantined=1") || strings.Contains(logs.String(), path) || strings.Contains(logs.String(), f.Executor.Config.WorkerTokenFile) {
		t.Fatalf("unsafe repair log: %s", logs.String())
	}
	f.git(f.root, "--git-dir", w.Mirror, "repack", "-ad")
	if err := w.Fetch(context.Background()); err != nil {
		t.Fatalf("fetch with packed local objects: %v", err)
	}
	localBlob := f.git(w.Tree, "rev-parse", "HEAD:local.txt")
	localPath := filepath.Join(w.Mirror, "objects", localBlob[:2], localBlob[2:])
	if err := os.MkdirAll(filepath.Dir(localPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.Fetch(context.Background()); !errors.Is(err, gitwork.ErrMirrorCorrupt) {
		t.Fatalf("unreadable local object: %v", err)
	}
}
func TestMirrorCorruptUnpublishedWorkHolds(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(map[bool]string{false: "open", true: "retry"}[retry], func(t *testing.T) {
			f := newPipeline(t, "approve")
			w := continuationWorkspace(t, f)
			head := continuationCommit(t, f, w.Tree, "local.txt", "local")
			if err := os.WriteFile(filepath.Join(w.Tree, "dirty.txt"), []byte("dirty"), 0600); err != nil {
				t.Fatal(err)
			}
			corruptMirrorObject(t, w.Mirror, head)
			source := filepath.Join(f.root, "source")
			continuationCommit(t, f, source, "upstream.txt", "upstream")
			f.git(source, "push", f.bare, "main")
			if retry {
				var d Descriptor
				if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
					t.Fatal(err)
				}
				d.View["retryFromBase"] = encode(map[string]int{"generation": d.Generation})
				f.Job.Raw = encode(d)
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			var view struct {
				Error struct{ Stage, Reason string } `json:"lastExecutionError"`
			}
			if retry && (err != nil || state.Status != "held" || state.HoldReason != "review_held" || json.Unmarshal(state.View, &view) != nil || view.Error.Stage != "implement" || !strings.Contains(view.Error.Reason, "破損")) || !retry && (err == nil || state.Status == "held") {
				t.Fatalf("state=%+v view=%+v err=%v", state, view, err)
			}
			quarantineObjects(t, f.Executor.Config.RuntimeDir, head)
			f.Job.LeaseEpoch++
			state, err = f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if retry && (err != nil || state.Status != "held" || state.HoldReason != "review_held" || !strings.Contains(string(state.View), "復元できません")) || !retry && (err == nil || state.Status == "held") {
				t.Fatalf("repeat state=%+v err=%v", state, err)
			}
			data, err := os.ReadFile(filepath.Join(w.Tree, "dirty.txt"))
			if err != nil || string(data) != "dirty" {
				t.Fatalf("dirty file: %q %v", data, err)
			}
			ref, err := os.ReadFile(filepath.Join(w.Mirror, "refs", "heads", filepath.FromSlash(w.Branch)))
			if err != nil || strings.TrimSpace(string(ref)) != head {
				t.Fatalf("branch: %q %v", ref, err)
			}
		})
	}
}

func TestMirrorFetchBatchDeadline(t *testing.T) {
	f := newPipeline(t, "approve")
	w := continuationWorkspace(t, f)
	continuationCommit(t, f, w.Tree, "local.txt", "local")
	quarantine := filepath.Join(f.Executor.Config.RuntimeDir, "control", "quarantine", "owner__project", "previous")
	if err := os.MkdirAll(quarantine, 0700); err != nil {
		t.Fatal(err)
	}
	missing := exec.Command("git", "--git-dir", w.Mirror, "mktree", "--missing")
	missing.Stdin = strings.NewReader("040000 tree 1111111111111111111111111111111111111111\tmissing\n")
	tree, err := missing.CombinedOutput()
	if err != nil {
		t.Fatalf("create missing reference: %v %s", err, tree)
	}
	f.git(f.root, "--git-dir", w.Mirror, "update-ref", "refs/tags/unrelated", strings.TrimSpace(string(tree)))
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(f.root, "delayed-git")
	script := fmt.Sprintf(`#!/usr/bin/env python3
import os, subprocess, sys, time
git = %q
if "cat-file" in sys.argv and "--batch" in sys.argv:
    child = subprocess.Popen([git] + sys.argv[1:], stdin=sys.stdin.buffer, stdout=subprocess.PIPE)
    sys.stdout.buffer.write(child.stdout.readline())
    sys.stdout.buffer.write(child.stdout.read(1))
    sys.stdout.buffer.flush()
    time.sleep(310)
    sys.exit(child.wait())
os.execv(git, [git] + sys.argv[1:])
`, git)
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	w.Config.Git = wrapper
	err = w.Fetch(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, gitwork.ErrMirrorCorrupt) {
		t.Fatalf("batch deadline: %v", err)
	}
}

func TestMirrorFetchLargeReachableHistory(t *testing.T) {
	f := newPipeline(t, "approve")
	w := continuationWorkspace(t, f)
	quarantine := filepath.Join(f.Executor.Config.RuntimeDir, "control", "quarantine", "owner__project", "previous")
	if err := os.MkdirAll(quarantine, 0700); err != nil {
		t.Fatal(err)
	}
	var input strings.Builder
	input.WriteString("commit refs/heads/large-history\ncommitter Test <test@example.invalid> 1700000000 +0000\ndata 5\nlarge\n")
	prefix := strings.Repeat(strings.Repeat("d", 200)+"/", 5)
	for i := 0; i < 9000; i++ {
		content := fmt.Sprintf("object-%d", i)
		fmt.Fprintf(&input, "M 100644 inline %sfile-%05d\ndata %d\n%s\n", prefix, i, len(content), content)
	}
	input.WriteString("\ndone\n")
	importer := exec.Command("git", "--git-dir", w.Mirror, "fast-import", "--quiet")
	importer.Stdin = strings.NewReader(input.String())
	if out, err := importer.CombinedOutput(); err != nil {
		t.Fatalf("create reachable history: %v %s", err, out)
	}
	dangling := exec.Command("git", "--git-dir", w.Mirror, "mktree", "--missing")
	dangling.Stdin = strings.NewReader("100644 blob 2222222222222222222222222222222222222222\tdangling.txt\n")
	if out, err := dangling.CombinedOutput(); err != nil {
		t.Fatalf("create dangling tree: %v %s", err, out)
	}
	missing := exec.Command("git", "--git-dir", w.Mirror, "mktree", "--missing")
	missing.Stdin = strings.NewReader("040000 tree 1111111111111111111111111111111111111111\tmissing\n")
	treeOutput, err := missing.CombinedOutput()
	if err != nil {
		t.Fatalf("create unreachable tree: %v %s", err, treeOutput)
	}
	treeID := strings.TrimSpace(string(treeOutput))
	ref := exec.Command("git", "--git-dir", w.Mirror, "update-ref", "refs/tags/unrelated", treeID)
	if out, err := ref.CombinedOutput(); err != nil {
		t.Fatalf("create unrelated reference: %v %s", err, out)
	}
	fsck := exec.Command("git", "--git-dir", w.Mirror, "fsck", "--full")
	if out, err := fsck.CombinedOutput(); err == nil || !strings.Contains(string(out), "missing") {
		t.Fatalf("expected missing unreachable object: %v %s", err, out)
	}
	list := exec.Command("git", "--git-dir", w.Mirror, "rev-list", "--objects", "--branches")
	pipe, err := list.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := list.Start(); err != nil {
		t.Fatal(err)
	}
	length, err := io.Copy(io.Discard, pipe)
	if err != nil {
		t.Fatal(err)
	}
	if err := list.Wait(); err != nil {
		t.Fatal(err)
	}
	if length <= 8<<20 {
		t.Fatalf("reachable listing is only %d bytes", length)
	}
	logPath := filepath.Join(f.root, "git-calls")
	wrapper := filepath.Join(f.root, "count-git")
	script := fmt.Sprintf("#!/bin/sh\nprintf 'call\\n' >> %q\nexec /usr/bin/git \"$@\"\n", logPath)
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	w.Config.Git = wrapper
	if err := w.Fetch(context.Background()); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(calls), "call\n"); count > 10 || count < 4 {
		t.Fatalf("unexpected Git invocation count: %d", count)
	}
	id := f.git(f.root, "--git-dir", w.Mirror, "rev-parse", "refs/heads/large-history:"+prefix+"file-08999")
	path := filepath.Join(w.Mirror, "objects", id[:2], id[2:])
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.Fetch(context.Background()); !errors.Is(err, gitwork.ErrMirrorCorrupt) {
		t.Fatalf("corrupt reachable object: %v", err)
	}
}
