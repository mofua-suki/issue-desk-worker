package execution

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"issue-desk-worker/internal/gitwork"
	"issue-desk-worker/internal/intake"
	workerruntime "issue-desk-worker/internal/runtime"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func mirrorTreeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		value := info.Mode().String()
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			value += fmt.Sprintf(" %x", sha256.Sum256(data))
		} else if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			value += target
		}
		result[rel] = value
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestMirrorRecoverableCorruptionStopsRequiredContinuation(t *testing.T) {
	f, r, _ := recoveryFixture(t)
	mirror := filepath.Join(f.Executor.Config.RuntimeDir, "control", "repos", "owner__project.git")
	id := f.git(f.root, "--git-dir", mirror, "rev-parse", "refs/remotes/origin/main")
	corruptMirrorObject(t, mirror, id)
	if err := os.WriteFile(filepath.Join(r.Tree, "untracked.txt"), []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	beforeMirror, beforeTree := mirrorTreeSnapshot(t, mirror), mirrorTreeSnapshot(t, r.Tree)
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	var recovery *gitwork.MirrorRecoveryRequired
	if !errors.As(err, &recovery) || errors.Is(err, gitwork.ErrMirrorCorrupt) || len(recovery.Objects) != 1 || recovery.Objects[0] != id {
		t.Fatalf("state=%+v recovery=%+v err=%v", state, recovery, err)
	}
	if len(f.Calls) != 0 || !reflect.DeepEqual(beforeMirror, mirrorTreeSnapshot(t, mirror)) || !reflect.DeepEqual(beforeTree, mirrorTreeSnapshot(t, r.Tree)) {
		t.Fatal("continuation changed the mirror or saved workspace, or ran a provider")
	}
	path := gitwork.RecoveryTree(f.Executor.gitConfig(), r.Repo, r.ID, r.Generation, f.Job.LeaseEpoch)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovery tree exists: %v", err)
	}
}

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
func TestMirrorCorruptObjectRepairsAndFetches(t *testing.T) {
	f := newPipeline(t, "approve")
	w := continuationWorkspace(t, f)
	head := continuationCommit(t, f, w.Tree, "local.txt", "local")
	if err := os.WriteFile(filepath.Join(w.Tree, "dirty.txt"), []byte("dirty"), 0600); err != nil {
		t.Fatal(err)
	}
	id := f.git(f.root, "--git-dir", w.Mirror, "rev-parse", "refs/remotes/origin/main")
	path := corruptMirrorObject(t, w.Mirror, id)
	source := filepath.Join(f.root, "source")
	continuationCommit(t, f, source, "upstream.txt", "upstream")
	f.git(source, "push", f.bare, "main")
	var recovery *gitwork.MirrorRecoveryRequired
	if err := w.Fetch(context.Background()); !errors.As(err, &recovery) || errors.Is(err, gitwork.ErrMirrorCorrupt) || len(recovery.Objects) != 1 || recovery.Objects[0] != id {
		t.Fatalf("recovery: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || len(data) != 0 {
		t.Fatalf("corrupt object changed: %v", err)
	}
	if got := f.git(w.Tree, "show", "HEAD:local.txt"); got != "local" {
		t.Fatalf("local branch content: %q", got)
	}
	if f.git(f.root, "--git-dir", w.Mirror, "rev-parse", "refs/remotes/origin/main") != id {
		t.Fatal("remote ref changed")
	}
	if f.git(w.Tree, "rev-parse", "HEAD") != head {
		t.Fatal("local commit changed")
	}
	data, err := os.ReadFile(filepath.Join(w.Tree, "dirty.txt"))
	if err != nil || string(data) != "dirty" {
		t.Fatalf("dirty file: %q %v", data, err)
	}
}
func TestMirrorCorruptUnpublishedWorkDiagnostic(t *testing.T) {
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
			before, err := f.Executor.Store.Load(f.Job.ID)
			if err != nil {
				t.Fatal(err)
			}
			beforeJSON, _ := json.Marshal(before)
			api := &diagnosticRunnerAPI{assignment: intake.Assignment{Job: &f.Job, Lease: &intake.Lease{Epoch: f.Job.LeaseEpoch, ExpiresAt: time.Now().Add(time.Minute)}}, states: make(chan intake.State, 1)}
			executor := diagnosticRunnerExecutor{executor: f.Executor, errors: make(chan error, 1)}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			go func() {
				done <- (workerruntime.Runner{API: api, Executor: executor, Capacity: 1, RenewInterval: time.Hour}).Run(ctx)
			}()
			state, err := <-api.states, <-executor.errors
			cancel()
			<-done
			log.SetOutput(old)
			var view struct {
				Error map[string]string `json:"lastExecutionError"`
			}
			if json.Unmarshal(state.View, &view) != nil || view.Error["kind"] != "execution_error" || view.Error["reason"] != "制御用リポジトリが破損し、ローカルの作業を復元できません" || view.Error["stage"] != "implement" || view.Error["at"] == "" || strings.Contains(logs.String()+string(state.View), head) || strings.Contains(logs.String()+string(state.View), f.Executor.Config.WorkerTokenFile) {
				t.Fatalf("unsafe report: state=%+v log=%s", state, logs.String())
			}
			check := func(stateStatus, holdReason string, err error) {
				t.Helper()
				var diagnostic *ExecutionError
				if !errors.Is(err, gitwork.ErrMirrorCorrupt) || !errors.As(err, &diagnostic) || diagnostic.SafeExecutionReason() != "制御用リポジトリが破損し、ローカルの作業を復元できません" || diagnostic.ExecutionStage() != "implement" || stateStatus == "held" || holdReason == "review_held" {
					t.Fatalf("status=%s hold=%s err=%v", stateStatus, holdReason, err)
				}
			}
			check(state.Status, state.HoldReason, err)
			if retry {
				after, loadErr := f.Executor.Store.Load(f.Job.ID)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				afterJSON, _ := json.Marshal(after)
				if !bytes.Equal(beforeJSON, afterJSON) {
					t.Fatal("retry changed saved journal")
				}
				checks := 0
				_, fenceErr := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error {
					checks++
					if checks == 2 {
						return intake.ErrJobReleased
					}
					return nil
				})
				if !errors.Is(fenceErr, intake.ErrJobReleased) {
					t.Fatalf("lease lost after retry preparation: %v", fenceErr)
				}
			}
			corrupt := filepath.Join(w.Mirror, "objects", head[:2], head[2:])
			if data, err := os.ReadFile(corrupt); err != nil || len(data) != 0 {
				t.Fatalf("corrupt object changed: %v", err)
			}
			f.Job.LeaseEpoch++
			state, err = f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			check(state.Status, state.HoldReason, err)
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

func TestMirrorRetryTransportAndLeaseBoundaries(t *testing.T) {
	for _, message := range []string{"connection refused", "unexpected disconnect", "early EOF"} {
		t.Run(message, func(t *testing.T) {
			f := newPipeline(t, "approve")
			continuationWorkspace(t, f)
			var d Descriptor
			if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
				t.Fatal(err)
			}
			d.View["retryFromBase"] = encode(map[string]int{"generation": d.Generation})
			f.Job.Raw = encode(d)
			before, err := f.Executor.Store.Load(f.Job.ID)
			if err != nil {
				t.Fatal(err)
			}
			beforeJSON, _ := json.Marshal(before)
			script := filepath.Join(f.root, "failed-git")
			writeFixtureGit(t, script, "#!/bin/sh\ncase \" $* \" in\n *' fetch '* ) echo '"+message+" secret-token' >&2; exit 128;;\nesac\nexec /usr/bin/git \"$@\"\n")
			f.Executor.Config.Git = script
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			log.SetOutput(old)
			var diagnostic *ExecutionError
			if err == nil || errors.Is(err, gitwork.ErrMirrorCorrupt) || !errors.As(err, &diagnostic) || diagnostic.SafeExecutionReason() == "制御用リポジトリが破損し、ローカルの作業を復元できません" || strings.Contains(logs.String()+string(state.View)+string(state.Result)+diagnostic.SafeExecutionReason(), "secret-token") {
				t.Fatalf("unexpected transport result: %+v %v", state, err)
			}
			after, err := f.Executor.Store.Load(f.Job.ID)
			if err != nil {
				t.Fatal(err)
			}
			afterJSON, _ := json.Marshal(after)
			if !bytes.Equal(beforeJSON, afterJSON) {
				t.Fatal("saved journal changed")
			}
		})
	}
	t.Run("lease lost", func(t *testing.T) {
		f := newPipeline(t, "approve")
		continuationWorkspace(t, f)
		var d Descriptor
		if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
			t.Fatal(err)
		}
		d.View["retryFromBase"] = encode(map[string]int{"generation": d.Generation})
		f.Job.Raw = encode(d)
		_, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return intake.ErrJobReleased })
		if !errors.Is(err, intake.ErrJobReleased) || errors.Is(err, gitwork.ErrMirrorCorrupt) {
			t.Fatalf("lease loss: %v", err)
		}
	})
}

func TestMirrorFetchBatchDeadline(t *testing.T) {
	f := newPipeline(t, "approve")
	w := continuationWorkspace(t, f)
	continuationCommit(t, f, w.Tree, "local.txt", "local")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(f.root, "delayed-git")
	script := fmt.Sprintf(`#!/usr/bin/env python3
import os, sys, time
git = %q
if "fsck" in sys.argv:
    time.sleep(310)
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
	if err := w.Fetch(context.Background()); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	id := f.git(f.root, "--git-dir", w.Mirror, "rev-parse", "refs/heads/large-history:"+prefix+"file-08999")
	path := filepath.Join(w.Mirror, "objects", id[:2], id[2:])
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	var recovery *gitwork.MirrorRecoveryRequired
	if err := w.Fetch(context.Background()); !errors.As(err, &recovery) || len(recovery.Objects) != 1 || recovery.Objects[0] != id {
		t.Fatalf("packed object recovery: %v", err)
	}
}
