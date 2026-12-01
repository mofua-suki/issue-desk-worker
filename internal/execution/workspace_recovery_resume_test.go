package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"issue-desk-worker/internal/journal"
	"issue-desk-worker/internal/providers"
)

func recoveryFixture(t *testing.T) (*pipelineFixture, *journal.Record, string) {
	t.Helper()
	f := newPipeline(t, "approve")
	f.AllowUsage = true
	w := continuationWorkspace(t, f)
	head := continuationCommit(t, f, w.Tree, "feature.txt", "accepted feature\n")
	d := continuationDescriptor(t, f, head)
	f.Job.Raw = encode(d)
	r := &journal.Record{ID: 1, Repo: d.Repo, Issue: 7, Stage: "test", Branch: f.Branch, Provider: "codex", Tree: w.Tree, Head: head, Runs: 1, Result: implementationFixture()}
	if err := f.Executor.Store.Save(r); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(f.root, "fail-old-open")
	writeFixtureGit(t, script, "#!/bin/sh\nif [ \"$PWD\" = '"+w.Tree+"' ]; then case \" $* \" in *' branch --show-current '*) exit 1;; esac; fi\nexec /usr/bin/git \"$@\"\n")
	f.Executor.Config.Git = script
	return f, r, head
}

func TestWorkspaceRecoveryResumesSavedStage(t *testing.T) {
	f, r, head := recoveryFixture(t)
	marker := filepath.Join(f.root, "tests-run")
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
		t.Fatalf("execution: %v; state=%+v", err, state)
	}
	saved, err := f.Executor.Store.Load(r.ID)
	if err != nil || saved.Tree == r.Tree || f.git(saved.Tree, "rev-parse", "HEAD") != head {
		t.Fatalf("recovery: %+v, %v", saved, err)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "x" || implementations != 0 || saved.Runs != r.Runs {
		t.Fatalf("test=%q implementations=%d runs=%d err=%v", data, implementations, saved.Runs, err)
	}
	t.Run("redistribution and approved head", func(t *testing.T) {
		f, r, head := recoveryFixture(t)
		var d Descriptor
		if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
			t.Fatal(err)
		}
		r.Epoch = f.Job.LeaseEpoch
		w, held, err := f.Executor.openRequiredContinuationWorkspace(context.Background(), d, r, "main", func(context.Context) error { return nil })
		if err != nil || held != nil || w == nil {
			t.Fatalf("initial recovery: %v %+v", err, held)
		}
		loaded, err := f.Executor.Store.Load(r.ID)
		if err != nil || loaded.Recovery == nil {
			t.Fatalf("recovery not saved: %+v %v", loaded, err)
		}
		loaded.Epoch++
		again, held, err := f.Executor.openRequiredContinuationWorkspace(context.Background(), d, loaded, "main", func(context.Context) error { return nil })
		if err != nil || held != nil || again == nil || again.Tree != w.Tree || f.git(again.Tree, "rev-parse", "HEAD") != head {
			t.Fatalf("redistribution: %+v %+v %v", again, held, err)
		}
		bad := *loaded
		badRecovery := *loaded.Recovery
		badRecovery.Head = f.git(badRecovery.OldTree, "rev-parse", "HEAD^")
		bad.Recovery = &badRecovery
		_, _, err = f.Executor.openRequiredContinuationWorkspace(context.Background(), d, &bad, "main", func(context.Context) error { return nil })
		if err == nil || f.git(again.Tree, "rev-parse", "HEAD") != head {
			t.Fatalf("mismatched recovery reused: %v", err)
		}
		if err := again.Push(context.Background()); err != nil {
			t.Fatal(err)
		}
		f.pull, f.head = true, head
		loaded.PR, d.PR = 1, 1
		generation, pr, verified := d.Generation, d.PR, true
		p := finalApprovalPublication{Generation: &generation, Branch: d.Branch, PR: &pr, HeadSHA: head, Verified: &verified}
		continuationCommit(t, f, again.Tree, "later.txt", "later")
		_, held, err = f.Executor.openFinalPublication(context.Background(), d, p, loaded, "main", func(context.Context) error { return nil })
		if err != nil || held == nil || held.Status != "held" || held.HoldReason != "review_held" {
			t.Fatalf("approved mismatch: %+v %v", held, err)
		}
		f.git(again.Tree, "checkout", "--detach", head+"^")
		_, held, err = f.Executor.openFinalPublication(context.Background(), d, p, loaded, "main", func(context.Context) error { return nil })
		if err != nil || held == nil || held.Status != "held" || held.HoldReason != "review_held" {
			t.Fatalf("approved earlier head: %+v %v", held, err)
		}
	})
}

func TestWorkspaceRecoveryPreservesPendingArtifacts(t *testing.T) {
	f, r, head := recoveryFixture(t)
	for _, name := range []string{"staged", "unstaged", "untracked"} {
		if err := os.WriteFile(filepath.Join(r.Tree, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.git(r.Tree, "add", "staged", "unstaged")
	if err := os.WriteFile(filepath.Join(r.Tree, "unstaged"), []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	r.Usage = append(r.Usage, encode(map[string]any{"tokens": 3}))
	if err := f.Executor.Store.Save(r); err != nil {
		t.Fatal(err)
	}
	before := f.git(r.Tree, "status", "--porcelain")
	indexPath := f.git(r.Tree, "rev-parse", "--git-path", "index")
	if !filepath.IsAbs(indexPath) {
		indexPath = filepath.Join(r.Tree, indexPath)
	}
	indexBefore, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(f.root, "before-create.json")
	beforeStatus := filepath.Join(f.root, "before-create.status")
	beforeIndex := filepath.Join(f.root, "before-create.index")
	script := filepath.Join(f.root, "observe-create")
	journalPath := filepath.Join(f.Executor.Config.RuntimeDir, "state", "job-1.json")
	body := fmt.Sprintf("#!/bin/sh\nif [ \"$PWD\" = '%s' ]; then case \" $* \" in *' branch --show-current '*) exit 1;; esac; fi\ncase \" $* \" in *' worktree add '*) cp '%s' '%s'; GIT_OPTIONAL_LOCKS=0 /usr/bin/git -C '%s' status --porcelain > '%s'; /usr/bin/git -C '%s' show :staged > '%s';; esac\nexec /usr/bin/git \"$@\"\n", r.Tree, journalPath, snapshot, r.Tree, beforeStatus, r.Tree, beforeIndex)
	writeFixtureGit(t, script, body)
	f.Executor.Config.Git = script
	_, err = f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	saved, err := f.Executor.Store.Load(r.ID)
	if err != nil || saved.Tree == r.Tree {
		t.Fatalf("recovery: %+v %v", saved, err)
	}
	data, err := os.ReadFile(snapshot)
	var beforeCreate journal.Record
	if err != nil || json.Unmarshal(data, &beforeCreate) != nil || string(beforeCreate.Result) != string(r.Result) || len(beforeCreate.Usage) != 1 || string(beforeCreate.Usage[0]) != string(r.Usage[0]) || beforeCreate.UsageSent != 0 {
		t.Fatalf("unsent artifacts before creation: %+v %v", beforeCreate, err)
	}
	statusAtCreation, statusErr := os.ReadFile(beforeStatus)
	indexAtCreation, indexErr := os.ReadFile(beforeIndex)
	if statusErr != nil || indexErr != nil || strings.TrimSpace(string(statusAtCreation)) != before || string(indexAtCreation) != "staged" || f.git(r.Tree, "show", ":staged") != "staged" {
		t.Fatalf("index or status changed: %q %q %v %v", statusAtCreation, indexAtCreation, statusErr, indexErr)
	}
	if len(saved.Usage) < 1 || string(saved.Usage[0]) != string(r.Usage[0]) || string(saved.Result) != string(r.Result) {
		t.Fatalf("unsent result or usage lost: result=%s usage=%+v", saved.Result, saved.Usage)
	}
	indexAfter, err := os.ReadFile(indexPath)
	if err != nil || !bytes.Equal(indexBefore, indexAfter) {
		t.Fatalf("old index changed: %v", err)
	}
	if got := f.git(r.Tree, "status", "--porcelain"); got != before || f.git(r.Tree, "rev-parse", "HEAD") != head {
		t.Fatalf("old artifacts changed: %s", got)
	}
	for name, want := range map[string]string{"staged": "staged", "unstaged": "modified", "untracked": "untracked"} {
		data, err := os.ReadFile(filepath.Join(r.Tree, name))
		if err != nil || strings.TrimSpace(string(data)) != want {
			t.Fatalf("%s: %q %v", name, data, err)
		}
	}
	for _, mode := range []string{"verification", "lease", "fetch"} {
		t.Run(mode, func(t *testing.T) {
			f, original, head := recoveryFixture(t)
			original.Usage = append(original.Usage, encode(map[string]any{"tokens": 5}))
			if err := f.Executor.Store.Save(original); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(original.Tree, "unsent"), []byte("retained"), 0600); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(f.root, "verified")
			wrapper := filepath.Join(f.root, "recovery-fail")
			body := fmt.Sprintf("#!/bin/sh\ncase \" $* \" in *' fetch --prune origin '*) %s;; esac\nif [ \"$PWD\" = '%s' ]; then case \" $* \" in *' branch --show-current '*) exit 1;; *' diff --binary '*) %s;; *' ls-files --others '*) touch '%s';; esac; fi\nexec /usr/bin/git \"$@\"\n", map[string]string{"verification": ":", "lease": ":", "fetch": "exit 1"}[mode], original.Tree, map[string]string{"verification": "exit 1", "lease": ":", "fetch": ":"}[mode], marker)
			writeFixtureGit(t, wrapper, body)
			f.Executor.Config.Git = wrapper
			lost := errors.New("lease lost")
			fence := func(context.Context) error {
				if mode == "lease" {
					if _, err := os.Stat(marker); err == nil {
						return lost
					}
				}
				return nil
			}
			_, err := f.Executor.Execute(context.Background(), f.Job, fence)
			if err == nil || (mode == "lease" && !errors.Is(err, lost)) {
				t.Fatalf("expected failure: %v", err)
			}
			trees, err := filepath.Glob(filepath.Join(filepath.Dir(original.Tree), "job-1-recovery-*"))
			if err != nil || len(trees) != 0 || len(f.Calls) != 0 || f.git(original.Tree, "rev-parse", "HEAD") != head || f.git(original.Tree, "branch", "--show-current") != original.Branch {
				t.Fatalf("changed artifacts: trees=%v calls=%v err=%v", trees, f.Calls, err)
			}
			saved, err := f.Executor.Store.Load(original.ID)
			if err != nil || saved == nil || saved.Tree != original.Tree || saved.Head != original.Head || saved.Recovery != nil || string(saved.Result) != string(original.Result) || len(saved.Usage) != 1 || string(saved.Usage[0]) != string(original.Usage[0]) || saved.UsageSent != 0 {
				t.Fatalf("journal changed: %+v %v", saved, err)
			}
			content, err := os.ReadFile(filepath.Join(original.Tree, "unsent"))
			if err != nil || string(content) != "retained" {
				t.Fatalf("unsent file changed: %q %v", content, err)
			}
		})
	}
	t.Run("unresolved merge", func(t *testing.T) {
		f, r, _ := recoveryFixture(t)
		other := filepath.Join(f.root, "other-worktree")
		f.git(r.Tree, "worktree", "add", "-b", "conflicting-fixture", other, "HEAD")
		continuationCommit(t, f, other, "README.md", "other\n")
		head := continuationCommit(t, f, r.Tree, "README.md", "local\n")
		r.Head = head
		d := continuationDescriptor(t, f, head)
		f.Job.Raw = encode(d)
		if err := f.Executor.Store.Save(r); err != nil {
			t.Fatal(err)
		}
		merge := exec.Command("git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "merge", "--no-edit", "conflicting-fixture")
		merge.Dir = r.Tree
		merge.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := merge.CombinedOutput(); err == nil || !strings.Contains(string(out), "CONFLICT") {
			t.Fatalf("fixture merge did not conflict: %s %v", out, err)
		}
		_, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
		if err == nil {
			t.Fatal("unresolved merge resumed")
		}
		trees, err := filepath.Glob(filepath.Join(filepath.Dir(r.Tree), "job-1-recovery-*"))
		if err != nil || len(trees) != 0 || len(f.Calls) != 0 || f.git(r.Tree, "rev-parse", "HEAD") != head || f.git(r.Tree, "diff", "--name-only", "--diff-filter=U") != "README.md" {
			t.Fatalf("conflict not retained: %v %v %v", trees, f.Calls, err)
		}
	})
	for _, dirty := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleanup dirty=%v", dirty), func(t *testing.T) {
			f, r, _ := recoveryFixture(t)
			var d Descriptor
			if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
				t.Fatal(err)
			}
			r.Epoch = f.Job.LeaseEpoch
			w, held, err := f.Executor.openRequiredContinuationWorkspace(context.Background(), d, r, "main", func(context.Context) error { return nil })
			if err != nil || held != nil || w == nil {
				t.Fatalf("recovery: %v %+v", err, held)
			}
			old := r.Recovery.OldTree
			if dirty {
				if err := os.WriteFile(filepath.Join(old, "unsent"), []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			r.Stage, r.FinalReported = "done", true
			if err := f.Executor.Store.Save(r); err != nil {
				t.Fatal(err)
			}
			f.closed = true
			(&WorkspaceCleaner{Executor: f.Executor}).Cleanup(context.Background(), []string{r.Repo})
			if _, err := os.Stat(w.Tree); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("recovered tree remains: %v", err)
			}
			_, err = os.Stat(old)
			if dirty && err != nil || !dirty && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("old tree dirty=%v: %v", dirty, err)
			}
		})
	}
	t.Run("explicit retry retains recovered tree record", func(t *testing.T) {
		f, r, _ := recoveryFixture(t)
		var d Descriptor
		if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
			t.Fatal(err)
		}
		r.Epoch = f.Job.LeaseEpoch
		w, held, err := f.Executor.openRequiredContinuationWorkspace(context.Background(), d, r, "main", func(context.Context) error { return nil })
		if err != nil || held != nil || w == nil {
			t.Fatalf("recovery: %v %+v", err, held)
		}
		d.Generation++
		if err := f.Executor.resetRetryBase(context.Background(), d, r); err != nil {
			t.Fatal(err)
		}
		saved, err := f.Executor.Store.Load(r.ID)
		if err != nil || saved.Recovery != nil || len(saved.RetiredRecoveries) != 1 || saved.RetiredRecoveries[0].Tree != w.Tree {
			t.Fatalf("retry lost recovery record: %+v %v", saved, err)
		}
		if _, err := os.Stat(w.Tree); err != nil {
			t.Fatalf("retry lost recovered tree: %v", err)
		}
	})
}

func TestWorkspaceRecoveryInterruptedAfterCreation(t *testing.T) {
	for _, newEpoch := range []bool{false, true} {
		t.Run(fmt.Sprintf("new epoch=%v", newEpoch), func(t *testing.T) {
			f, original, head := recoveryFixture(t)
			marker := filepath.Join(f.root, "tests-run-after-interruption")
			f.Executor.Config.Repositories[0].TestCommand = fixtureShellCommand(f, "printf x >> '"+marker+"'")
			lost := errors.New("lease lost after creation")
			fence := func(context.Context) error {
				trees, err := filepath.Glob(filepath.Join(filepath.Dir(original.Tree), "job-1-recovery-*"))
				if err != nil {
					return err
				}
				if len(trees) > 0 {
					return lost
				}
				return nil
			}
			_, err := f.Executor.Execute(context.Background(), f.Job, fence)
			if !errors.Is(err, lost) {
				t.Fatalf("expected lease loss: %v", err)
			}
			saved, err := f.Executor.Store.Load(original.ID)
			if err != nil || saved.PendingRecovery == nil || saved.Recovery != nil || saved.Tree != original.Tree {
				t.Fatalf("pending: %+v %v", saved, err)
			}
			pending := *saved.PendingRecovery
			if _, err := os.Stat(pending.Tree); err != nil {
				t.Fatal(err)
			}
			if newEpoch {
				f.Job.LeaseEpoch++
				f.CurrentLeaseEpoch = f.Job.LeaseEpoch
			}
			_, err = f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			saved, err = f.Executor.Store.Load(original.ID)
			if err != nil || saved.PendingRecovery != nil || saved.Recovery == nil || saved.Tree != pending.Tree || f.git(saved.Tree, "rev-parse", "HEAD") != head {
				t.Fatalf("resumed: %+v %v", saved, err)
			}
			data, err := os.ReadFile(marker)
			if err != nil || string(data) != "x" || saved.Runs != original.Runs {
				t.Fatalf("test=%q runs=%d err=%v", data, saved.Runs, err)
			}
		})
	}
}

func TestWorkspaceRecoveryRetryPreservesOldChanges(t *testing.T) {
	f, r, head := recoveryFixture(t)
	oldResult := append(json.RawMessage(nil), r.Result...)
	var d Descriptor
	if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
		t.Fatal(err)
	}
	r.Epoch = f.Job.LeaseEpoch
	r.Usage = append(r.Usage, encode(map[string]int{"tokens": 9}))
	if err := f.Executor.Store.Save(r); err != nil {
		t.Fatal(err)
	}
	old := r.Tree
	oldBranch := r.Branch
	for _, name := range []string{"staged", "unstaged", "untracked"} {
		if err := os.WriteFile(filepath.Join(old, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.git(old, "add", "staged", "unstaged")
	if err := os.WriteFile(filepath.Join(old, "unstaged"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	w, held, err := f.Executor.openRequiredContinuationWorkspace(context.Background(), d, r, "main", func(context.Context) error { return nil })
	if err != nil || held != nil || w == nil {
		t.Fatalf("recovery: %v %+v", err, held)
	}
	d.Generation++
	d.View["retryFromBase"] = encode(map[string]int{"generation": d.Generation})
	f.Job.Raw = encode(d)
	_, err = f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	saved, err := f.Executor.Store.Load(r.ID)
	if err != nil || saved.RetryTreeGeneration == nil || saved.Tree == old || saved.Tree == w.Tree || len(saved.RetiredRecoveries) != 1 {
		t.Fatalf("retry: %+v %v", saved, err)
	}
	if len(saved.RetiredRecoveryResults) != 1 || !bytes.Equal(saved.RetiredRecoveryResults[0], oldResult) {
		t.Fatalf("retry lost saved result: %+v", saved.RetiredRecoveryResults)
	}
	if len(saved.Usage) == 0 || !bytes.Equal(saved.Usage[0], r.Usage[0]) {
		t.Fatalf("retry lost usage: %+v", saved.Usage)
	}
	if f.git(old, "rev-parse", "HEAD") != head || f.git(old, "symbolic-ref", "--short", "HEAD") != oldBranch || f.git(old, "show", ":staged") != "staged" || f.git(old, "show", ":unstaged") != "unstaged" {
		t.Fatal("old commit or index changed")
	}
	for name, want := range map[string]string{"staged": "staged", "unstaged": "changed", "untracked": "untracked"} {
		data, err := os.ReadFile(filepath.Join(old, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s: %q %v", name, data, err)
		}
	}
	saved.Stage, saved.FinalReported = "done", true
	if err := f.Executor.Store.Save(saved); err != nil {
		t.Fatal(err)
	}
	f.closed = true
	(&WorkspaceCleaner{Executor: f.Executor}).Cleanup(context.Background(), []string{saved.Repo})
	for name, want := range map[string]string{"staged": "staged", "unstaged": "changed", "untracked": "untracked"} {
		data, err := os.ReadFile(filepath.Join(old, name))
		if err != nil || string(data) != want {
			t.Fatalf("after cleanup %s: %q %v", name, data, err)
		}
	}
	if f.git(old, "rev-parse", "HEAD") != head || f.git(old, "show", ":staged") != "staged" {
		t.Fatal("cleanup changed old commit or index")
	}
}

func TestWorkspaceRecoveryJournalSaveFailureAfterCreation(t *testing.T) {
	f, original, head := recoveryFixture(t)
	marker := filepath.Join(f.root, "after-save-failure-test")
	f.Executor.Config.Repositories[0].TestCommand = fixtureShellCommand(f, "printf x >> '"+marker+"'")
	stateDir := filepath.Join(f.Executor.Config.RuntimeDir, "state")
	backup := stateDir + "-fixture-backup"
	sabotaged := false
	fence := func(context.Context) error {
		trees, err := filepath.Glob(filepath.Join(filepath.Dir(original.Tree), "job-1-recovery-*"))
		if err != nil {
			return err
		}
		if len(trees) > 0 && !sabotaged {
			if err := os.Rename(stateDir, backup); err != nil {
				return err
			}
			if err := os.WriteFile(stateDir, []byte("fixture"), 0600); err != nil {
				return err
			}
			sabotaged = true
		}
		return nil
	}
	_, runErr := f.Executor.Execute(context.Background(), f.Job, fence)
	if !sabotaged {
		t.Fatal("fixture did not interrupt the journal save")
	}
	if err := os.Remove(stateDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, stateDir); err != nil {
		t.Fatal(err)
	}
	if runErr == nil {
		t.Fatal("journal save failure was not reported")
	}
	saved, err := f.Executor.Store.Load(original.ID)
	if err != nil || saved.PendingRecovery == nil {
		t.Fatalf("pending: %+v %v", saved, err)
	}
	tree := saved.PendingRecovery.Tree
	_, err = f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	saved, err = f.Executor.Store.Load(original.ID)
	if err != nil || saved.PendingRecovery != nil || saved.Tree != tree || saved.Recovery == nil || f.git(tree, "rev-parse", "HEAD") != head {
		t.Fatalf("resume: %+v %v", saved, err)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "x" || saved.Runs != original.Runs {
		t.Fatalf("test=%q runs=%d err=%v", data, saved.Runs, err)
	}
}

func TestWorkspaceRecoveryInterruptedBeforeCreation(t *testing.T) {
	f, original, head := recoveryFixture(t)
	marker := filepath.Join(f.root, "fail-first-recovery-add")
	script := filepath.Join(f.root, "fail-recovery-add-once")
	body := fmt.Sprintf("#!/bin/sh\nif [ \"$PWD\" = '%s' ]; then case \" $* \" in *' branch --show-current '*) exit 1;; esac; fi\ncase \" $* \" in *' worktree add '*) if [ ! -e '%s' ]; then touch '%s'; exit 1; fi;; esac\nexec /usr/bin/git \"$@\"\n", original.Tree, marker, marker)
	writeFixtureGit(t, script, body)
	f.Executor.Config.Git = script
	_, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err == nil {
		t.Fatal("creation failure was not reported")
	}
	saved, err := f.Executor.Store.Load(original.ID)
	if err != nil || saved.PendingRecovery == nil || saved.Recovery != nil || saved.Tree != original.Tree {
		t.Fatalf("pending: %+v %v", saved, err)
	}
	tree := saved.PendingRecovery.Tree
	if _, err := os.Stat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tree unexpectedly exists: %v", err)
	}
	_, err = f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	saved, err = f.Executor.Store.Load(original.ID)
	if err != nil || saved.PendingRecovery != nil || saved.Tree != tree || saved.Recovery == nil || f.git(tree, "rev-parse", "HEAD") != head {
		t.Fatalf("resume: %+v %v", saved, err)
	}
}
