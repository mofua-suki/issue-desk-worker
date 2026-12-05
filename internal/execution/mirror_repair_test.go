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
	"issue-desk-worker/internal/journal"
	"issue-desk-worker/internal/providers"
	workerruntime "issue-desk-worker/internal/runtime"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"issue-desk-worker/internal/gitea"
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

func TestMirrorRecoverableCorruptionResumesSavedStage(t *testing.T) {
	f, r, head := recoveryFixture(t)
	mirror := filepath.Join(f.Executor.Config.RuntimeDir, "control", "repos", "owner__project.git")
	id := f.git(f.root, "--git-dir", mirror, "rev-parse", "refs/remotes/origin/main")
	corruptMirrorObject(t, mirror, id)
	if err := os.WriteFile(filepath.Join(r.Tree, "untracked.txt"), []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	beforeTree := mirrorTreeSnapshot(t, r.Tree)
	marker := filepath.Join(f.root, "mirror-stage-runs")
	f.Executor.Config.Repositories[0].TestCommand = fixtureShellCommand(f, "printf x >> '"+marker+"'")
	implementations := 0
	original := f.Executor.Call
	f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
		if !req.Review {
			implementations++
		}
		return original(ctx, req)
	}
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	saved, err := f.Executor.Store.Load(r.ID)
	if err != nil || saved.Runs != r.Runs || f.git(saved.Tree, "rev-parse", "HEAD") != head {
		t.Fatalf("saved continuation: %+v %v", saved, err)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "x" || implementations != 0 {
		t.Fatalf("stage=%q implementations=%d err=%v", data, implementations, err)
	}
	if !reflect.DeepEqual(beforeTree, mirrorTreeSnapshot(t, r.Tree)) {
		t.Fatal("original worktree changed")
	}
}

func TestMirrorSavedRecoveryRepairsBeforeReadingSource(t *testing.T) {
	for _, mode := range []string{"pending", "recorded"} {
		t.Run(mode, func(t *testing.T) {
			f, r, head := recoveryFixture(t)
			var d Descriptor
			if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
				t.Fatal(err)
			}
			mirror := filepath.Join(f.Executor.Config.RuntimeDir, "control", "repos", "owner__project.git")
			f.git(f.root, "--git-dir", mirror, "push", f.bare, head+":refs/heads/recovery-source")
			target := gitwork.RecoveryTree(f.Executor.gitConfig(), r.Repo, r.ID, d.Generation, f.Job.LeaseEpoch)
			recovery := &journal.WorkspaceRecovery{OldTree: r.Tree, Tree: target, Head: head, Branch: r.Branch, Generation: d.Generation, Epoch: f.Job.LeaseEpoch}
			if mode == "pending" {
				r.PendingRecovery = recovery
			} else {
				f.git(f.root, "--git-dir", mirror, "worktree", "add", "--detach", target, head)
				r.Tree, r.Recovery = target, recovery
			}
			if err := f.Executor.Store.Save(r); err != nil {
				t.Fatal(err)
			}
			corruptMirrorObject(t, mirror, head)
			marker := filepath.Join(f.root, "saved-recovery-stage")
			f.Executor.Config.Repositories[0].TestCommand = fixtureShellCommand(f, "printf x >> '"+marker+"'")
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil {
				t.Fatalf("state=%+v err=%v", state, err)
			}
			saved, err := f.Executor.Store.Load(r.ID)
			if err != nil || saved.Tree != target || f.git(saved.Tree, "rev-parse", "HEAD") != head || saved.Runs != r.Runs {
				t.Fatalf("saved=%+v err=%v", saved, err)
			}
			data, err := os.ReadFile(marker)
			if err != nil || string(data) != "x" {
				t.Fatalf("stage=%q err=%v", data, err)
			}
		})
	}
}

func TestMirrorFinalPublicationRepairsSavedRecovery(t *testing.T) {
	for _, mode := range []string{"pending", "recorded"} {
		t.Run(mode, func(t *testing.T) {
			f, r, head := recoveryFixture(t)
			var d Descriptor
			if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
				t.Fatal(err)
			}
			mirror := filepath.Join(f.Executor.Config.RuntimeDir, "control", "repos", "owner__project.git")
			f.git(f.root, "--git-dir", mirror, "push", f.bare, head+":refs/heads/"+d.Branch)
			f.git(f.root, "--git-dir", mirror, "fetch", "origin")
			f.pull, f.head = true, head
			r.PR, d.PR, r.Epoch = 1, 1, f.Job.LeaseEpoch
			target := gitwork.RecoveryTree(f.Executor.gitConfig(), r.Repo, r.ID, d.Generation, r.Epoch)
			recovery := &journal.WorkspaceRecovery{OldTree: r.Tree, Tree: target, Head: head, Branch: r.Branch, Generation: d.Generation, Epoch: r.Epoch}
			if mode == "pending" {
				r.PendingRecovery = recovery
			} else {
				f.git(f.root, "--git-dir", mirror, "worktree", "add", "--detach", target, head)
				r.Tree, r.Recovery = target, recovery
			}
			if err := f.Executor.Store.Save(r); err != nil {
				t.Fatal(err)
			}
			corruptMirrorObject(t, mirror, head)
			generation, pr, verified := d.Generation, d.PR, true
			p := finalApprovalPublication{Generation: &generation, Branch: d.Branch, PR: &pr, HeadSHA: head, Verified: &verified}
			w, held, err := f.Executor.openFinalPublication(context.Background(), d, p, r, "main", func(context.Context) error { return nil })
			if err != nil || held != nil || w == nil || w.Tree != target || f.git(target, "rev-parse", "HEAD") != head {
				t.Fatalf("publication recovery: workspace=%+v held=%+v err=%v", w, held, err)
			}
			if r.Recovery == nil || r.PendingRecovery != nil || r.Recovery.Head != head {
				t.Fatalf("recovery record: %+v", r)
			}
			f.PullOverride = func(p *gitea.Pull) { p.Head.SHA = f.git(target, "rev-parse", "HEAD^") }
			_, held, err = f.Executor.openFinalPublication(context.Background(), d, p, r, "main", func(context.Context) error { return nil })
			if err != nil || held == nil || held.Status != "held" {
				t.Fatalf("changed approval target accepted: held=%+v err=%v", held, err)
			}
		})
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
	f.git(w.Tree, "add", "dirty.txt")
	if err := os.WriteFile(filepath.Join(w.Tree, "local.txt"), []byte("unstaged"), 0600); err != nil {
		t.Fatal(err)
	}
	beforeStatus := f.git(w.Tree, "status", "--porcelain")
	indexPath := f.git(w.Tree, "rev-parse", "--git-path", "index")
	if !filepath.IsAbs(indexPath) {
		indexPath = filepath.Join(w.Tree, indexPath)
	}
	beforeIndex, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	f.git(f.root, "--git-dir", w.Mirror, "update-ref", "refs/keep/local", head)
	beforeObjects := mirrorTreeSnapshot(t, filepath.Join(w.Mirror, "objects"))
	id := f.git(f.root, "--git-dir", w.Mirror, "rev-parse", "refs/remotes/origin/main")
	path := corruptMirrorObject(t, w.Mirror, id)
	source := filepath.Join(f.root, "source")
	continuationCommit(t, f, source, "upstream.txt", "upstream")
	f.git(source, "push", f.bare, "main")
	if err := w.Fetch(context.Background()); err != nil {
		t.Fatalf("repair: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || len(data) == 0 {
		t.Fatalf("object not repaired: %v", err)
	}
	afterObjects := mirrorTreeSnapshot(t, filepath.Join(w.Mirror, "objects"))
	for name, value := range beforeObjects {
		if name != filepath.Join(id[:2], id[2:]) && afterObjects[name] != value {
			t.Fatalf("other object changed: %s", name)
		}
	}
	afterIndex, err := os.ReadFile(indexPath)
	if err != nil || !bytes.Equal(beforeIndex, afterIndex) || f.git(w.Tree, "status", "--porcelain") != beforeStatus {
		t.Fatalf("index or pending changes changed: %v", err)
	}
	if f.git(f.root, "--git-dir", w.Mirror, "rev-parse", "refs/keep/local") != head {
		t.Fatal("local ref changed")
	}

	if got := f.git(w.Tree, "show", "HEAD:local.txt"); got != "local" {
		t.Fatalf("local branch content: %q", got)
	}
	if f.git(f.root, "--git-dir", w.Mirror, "rev-parse", "refs/remotes/origin/main") != f.git(source, "rev-parse", "HEAD") {
		t.Fatal("remote ref not fetched")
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
			// A Git failure may contain untrusted remote text or credentials.
			wrapper := filepath.Join(f.root, "mirror-error-git")
			writeFixtureGit(t, wrapper, "#!/bin/sh\n/usr/bin/git \"$@\"\nstatus=$?\ncase \" $* \" in *' fsck '*) exit \"$status\";; esac\nif [ \"$status\" -ne 0 ]; then echo 'mirror-private-diagnostic-marker' >&2; fi\nexit \"$status\"\n")
			f.Executor.Config.Git = wrapper
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(old)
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
			api := &diagnosticRunnerAPI{assignment: intake.Assignment{Job: &f.Job, Lease: &intake.Lease{Epoch: f.Job.LeaseEpoch, ExpiresAt: time.Now().Add(10 * time.Minute)}}, states: make(chan intake.State, 1)}
			executor := diagnosticRunnerExecutor{executor: f.Executor, errors: make(chan error, 1)}
			state, err := awaitMirrorDiagnostic(t, api, executor)
			log.SetOutput(old)
			if state.Status != "running" || len(state.Result) != 0 {
				t.Fatalf("diagnostic replaced the result: state=%+v", state)
			}
			// Check the whole report, not only the view.
			payload, marshalErr := json.Marshal(state)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			sent := logs.String() + string(payload)
			var view struct {
				Error map[string]string `json:"lastExecutionError"`
			}
			if json.Unmarshal(state.View, &view) != nil || view.Error["kind"] != "execution_error" || !mirrorDiagnosticReason(view.Error["reason"]) || view.Error["stage"] != "implement" || !validRFC3339(view.Error["at"]) || strings.Contains(sent, "mirror-private-diagnostic-marker") || strings.Contains(sent, head) || strings.Contains(sent, f.Executor.Config.WorkerTokenFile) {
				t.Fatalf("unsafe report: state=%+v log=%s", state, logs.String())
			}
			check := func(stateStatus, holdReason string, err error) {
				t.Helper()
				var diagnostic *ExecutionError
				if !errors.Is(err, gitwork.ErrMirrorCorrupt) || !errors.As(err, &diagnostic) || !mirrorDiagnosticReason(diagnostic.SafeExecutionReason()) || diagnostic.ExecutionStage() != "implement" || stateStatus == "held" || holdReason == "review_held" {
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

// awaitMirrorDiagnostic runs one assignment and fails instead of hanging when
// the runner never reports the diagnostic.
func awaitMirrorDiagnostic(t *testing.T, api *diagnosticRunnerAPI, executor diagnosticRunnerExecutor) (intake.State, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- (workerruntime.Runner{API: api, Executor: executor, Capacity: 1, RenewInterval: time.Hour}).Run(ctx)
	}()
	stopped := false
	defer func() {
		if stopped {
			return
		}
		cancel()
		timeout := time.After(time.Minute)
		for {
			select {
			case <-api.states:
			case <-done:
				return
			case <-timeout:
				return
			}
		}
	}()
	deadline := time.After(5 * time.Minute) // hang guard; the test leases last ten minutes
	var state intake.State
	var err error
	gotState, gotErr := false, false
	for !gotState || !gotErr {
		select {
		case state = <-api.states:
			if gotState {
				t.Fatalf("more than one state was reported: %+v", state)
			}
			gotState = true
		case err = <-executor.errors:
			gotErr = true
		case <-deadline:
			t.Fatalf("diagnostic was not reported: state=%v error=%v", gotState, gotErr)
		}
	}
	// Record every later report until the runner stops; only the diagnostic may be sent.
	cancel()
	for !stopped {
		select {
		case extra := <-api.states:
			t.Fatalf("state reported after the diagnostic: %+v", extra)
		case <-done:
			stopped = true
		case <-time.After(time.Minute):
			t.Fatal("runner did not stop")
		}
	}
	select {
	case extra := <-api.states:
		t.Fatalf("state reported after the diagnostic: %+v", extra)
	default:
	}
	return state, err
}

func validRFC3339(value string) bool {
	_, err := time.Parse(time.RFC3339Nano, value)
	return err == nil
}

func TestMirrorCorruptPackDiagnostic(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(map[bool]string{false: "open", true: "retry"}[retry], func(t *testing.T) {
			f := newPipeline(t, "approve")
			w := continuationWorkspace(t, f)
			continuationCommit(t, f, w.Tree, "local.txt", "local")
			f.git(f.root, "--git-dir", w.Mirror, "repack", "-ad")
			// Read the directory instead of globbing, so the temporary path is never a pattern.
			entries, err := os.ReadDir(filepath.Join(w.Mirror, "objects", "pack"))
			var packs []string
			for _, entry := range entries {
				if strings.HasSuffix(entry.Name(), ".pack") {
					packs = append(packs, filepath.Join(w.Mirror, "objects", "pack", entry.Name()))
				}
			}
			if err != nil || len(packs) != 1 {
				t.Fatalf("pack: %v %v", packs, err)
			}
			if err := os.Chmod(packs[0], 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(packs[0], []byte("corrupt pack"), 0600); err != nil {
				t.Fatal(err)
			}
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
			api := &diagnosticRunnerAPI{assignment: intake.Assignment{Job: &f.Job, Lease: &intake.Lease{Epoch: f.Job.LeaseEpoch, ExpiresAt: time.Now().Add(10 * time.Minute)}}, states: make(chan intake.State, 1)}
			executor := diagnosticRunnerExecutor{executor: f.Executor, errors: make(chan error, 1)}
			state, runErr := awaitMirrorDiagnostic(t, api, executor)
			var view struct {
				Error map[string]string `json:"lastExecutionError"`
			}
			if json.Unmarshal(state.View, &view) != nil || !errors.Is(runErr, gitwork.ErrMirrorCorrupt) || state.Status != "running" || len(state.Result) != 0 || state.HoldReason == "review_held" || view.Error["kind"] != "execution_error" || !mirrorDiagnosticReason(view.Error["reason"]) || view.Error["stage"] != "implement" || !validRFC3339(view.Error["at"]) {
				t.Fatalf("pack diagnostic: state=%+v error=%v", state, runErr)
			}
		})
	}
}

// mirrorDiagnosticReason reports whether reason is the fixed sentence followed by a stage.
func mirrorDiagnosticReason(reason string) bool {
	return strings.HasPrefix(reason, gitwork.ErrMirrorCorrupt.Error()+"（段: ")
}

func TestMirrorCorruptSecretStderrDiagnostic(t *testing.T) {
	f := newPipeline(t, "approve")
	w := continuationWorkspace(t, f)
	continuationCommit(t, f, w.Tree, "local.txt", "local")
	source := filepath.Join(f.root, "source")
	continuationCommit(t, f, source, "upstream.txt", "upstream")
	f.git(source, "push", f.bare, "main")
	// Every fsck fails, so the mirror cannot be restored; its stderr ends with a URL carrying a password.
	wrapper := filepath.Join(f.root, "fsck-fail-git")
	writeFixtureGit(t, wrapper, "#!/bin/sh\ncase \" $* \" in\n *' fsck '*) i=0; while [ $i -lt 40 ]; do echo 'error: padding padding padding padding'; i=$((i+1)); done >&2; echo 'fatal: see https://deploy:hunter2@example.invalid/o/r.git' >&2; exit 2;;\nesac\nexec /usr/bin/git \"$@\"\n")
	f.Executor.Config.Git = wrapper
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	api := &diagnosticRunnerAPI{assignment: intake.Assignment{Job: &f.Job, Lease: &intake.Lease{Epoch: f.Job.LeaseEpoch, ExpiresAt: time.Now().Add(10 * time.Minute)}}, states: make(chan intake.State, 1)}
	state, err := awaitMirrorDiagnostic(t, api, diagnosticRunnerExecutor{executor: f.Executor, errors: make(chan error, 1)})
	log.SetOutput(old)
	var view struct {
		Error map[string]string `json:"lastExecutionError"`
	}
	if json.Unmarshal(state.View, &view) != nil || !errors.Is(err, gitwork.ErrMirrorCorrupt) || !gitwork.IsMirrorTerminal(err) {
		t.Fatalf("not a terminal corruption: state=%+v err=%v", state, err)
	}
	reason := view.Error["reason"]
	sent := logs.String() + string(state.View)
	if !mirrorDiagnosticReason(reason) || !strings.Contains(reason, "検査用コピーのfsck") || !strings.Contains(reason, "fatal: see") || len(reason) > 700 {
		t.Fatalf("reason lacks the stage or tail, or is unbounded: %q", reason)
	}
	if !strings.Contains(logs.String(), "検査用コピーのfsck") || strings.Contains(sent, "hunter2") || strings.Contains(sent, "example.invalid/o/r.git") && strings.Contains(sent, "deploy:") {
		t.Fatalf("secret in the report: %s", sent)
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

func TestMirrorCorruptPreservesSavedFinalResult(t *testing.T) {
	// "held" is the stage finish saves with a held final result.
	for _, c := range []struct {
		name  string
		retry bool
		stage string
	}{{"open", false, "implement"}, {"open-held", false, "held"}, {"retry", true, "test"}} {
		retry := c.retry
		t.Run(c.name, func(t *testing.T) {
			f := newPipeline(t, "approve")
			w := continuationWorkspace(t, f)
			head := continuationCommit(t, f, w.Tree, "local.txt", "local")
			corruptMirrorObject(t, w.Mirror, head)
			source := filepath.Join(f.root, "source")
			continuationCommit(t, f, source, "upstream.txt", "upstream")
			f.git(source, "push", f.bare, "main")
			var d Descriptor
			if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
				t.Fatal(err)
			}
			if retry {
				d.View["retryFromBase"] = encode(map[string]int{"generation": d.Generation})
				f.Job.Raw = encode(d)
			}
			final := encode(intake.State{Status: "held", Result: encode(map[string]string{"summary": "previous result"})})
			record := &journal.Record{ID: f.Job.ID, Repo: d.Repo, Issue: d.Issue, Generation: d.Generation, Stage: c.stage, Branch: f.Branch, FinalState: final, FinalReported: true, Usage: []json.RawMessage{json.RawMessage(`{"tokens":17}`)}}
			if err := f.Executor.Store.Save(record); err != nil {
				t.Fatal(err)
			}
			before, err := f.Executor.Store.Load(f.Job.ID)
			if err != nil {
				t.Fatal(err)
			}
			api := &diagnosticRunnerAPI{assignment: intake.Assignment{Job: &f.Job, Lease: &intake.Lease{Epoch: f.Job.LeaseEpoch, ExpiresAt: time.Now().Add(10 * time.Minute)}}, states: make(chan intake.State, 1)}
			state, err := awaitMirrorDiagnostic(t, api, diagnosticRunnerExecutor{executor: f.Executor, errors: make(chan error, 1)})
			var diagnostic *ExecutionError
			var view struct {
				Error map[string]string `json:"lastExecutionError"`
			}
			if !errors.Is(err, gitwork.ErrMirrorCorrupt) || !errors.As(err, &diagnostic) || diagnostic.ExecutionStage() != record.Stage || state.Status != "running" || len(state.Result) != 0 || state.HoldReason != "" || json.Unmarshal(state.View, &view) != nil || view.Error["stage"] != record.Stage || view.Error["kind"] != "execution_error" || !mirrorDiagnosticReason(view.Error["reason"]) || !validRFC3339(view.Error["at"]) {
				t.Fatalf("state=%+v err=%v", state, err)
			}
			after, err := f.Executor.Store.Load(f.Job.ID)
			// The retry stops while preparing, before the open path flushes usage.
			if retry && !bytes.Equal(encode(before), encode(after)) {
				t.Fatalf("retry changed the saved record: before=%+v after=%+v", before, after)
			}
			if err != nil || after == nil || !bytes.Equal(after.FinalState, final) || !after.FinalReported || !bytes.Equal(encode(after.Usage), encode(record.Usage)) || after.Stage != record.Stage {
				t.Fatalf("saved result or usage changed: %+v err=%v", after, err)
			}
		})
	}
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
	if err := w.Fetch(context.Background()); err != nil {
		t.Fatalf("packed object repair: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || len(data) == 0 {
		t.Fatalf("packed object not repaired: %v", err)
	}
}
