package execution

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"issue-desk-worker/internal/gitwork"
)

func TestWorkspaceRecoveryCleanupProgressesPastDirtyRetries(t *testing.T) {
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
	config := gitwork.Config{Git: f.Executor.Config.Git, Root: f.Executor.Config.RuntimeDir}
	for generation := 0; generation < 5; generation++ {
		tree := gitwork.RetryTree(config, r.Repo, r.ID, generation)
		f.git(r.Tree, "worktree", "add", "--detach", tree, "HEAD")
		if err := os.WriteFile(filepath.Join(tree, "unsent"), []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
		r.RetiredRetryTrees = append(r.RetiredRetryTrees, generation)
	}
	r.Generation = 5
	r.Stage, r.FinalReported = "done", true
	if err := f.Executor.Store.Save(r); err != nil {
		t.Fatal(err)
	}
	f.closed = true
	cleaner := &WorkspaceCleaner{Executor: f.Executor}
	for i := 0; i < 3; i++ {
		cleaner.Cleanup(context.Background(), []string{r.Repo})
	}
	for _, generation := range r.RetiredRetryTrees {
		data, err := os.ReadFile(filepath.Join(gitwork.RetryTree(config, r.Repo, r.ID, generation), "unsent"))
		if err != nil || string(data) != "keep" {
			t.Fatalf("retry %d lost: %q %v", generation, data, err)
		}
	}
	if _, err := os.Stat(w.Tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clean recovery remains: %v", err)
	}
}

func TestWorkspaceRecoveryRefusesChangedPendingTree(t *testing.T) {
	f, original, _ := recoveryFixture(t)
	lost := errors.New("lease lost")
	fence := func(context.Context) error {
		paths, err := filepath.Glob(filepath.Join(filepath.Dir(original.Tree), "job-1-recovery-*"))
		if err != nil {
			return err
		}
		if len(paths) > 0 {
			return lost
		}
		return nil
	}
	if _, err := f.Executor.Execute(context.Background(), f.Job, fence); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	saved, err := f.Executor.Store.Load(original.ID)
	if err != nil || saved.PendingRecovery == nil {
		t.Fatalf("pending: %+v %v", saved, err)
	}
	tree := saved.PendingRecovery.Tree
	if err := os.WriteFile(filepath.Join(tree, "external-change"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := len(f.Calls)
	if _, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil }); err == nil {
		t.Fatal("changed recovery was reused")
	}
	saved, err = f.Executor.Store.Load(original.ID)
	if err != nil || saved.PendingRecovery == nil || saved.Tree != original.Tree || len(f.Calls) != calls {
		t.Fatalf("changed pending record: %+v %v", saved, err)
	}
	data, err := os.ReadFile(filepath.Join(tree, "external-change"))
	if err != nil || string(data) != "keep" {
		t.Fatalf("external change lost: %q %v", data, err)
	}
}

func TestWorkspaceRecoveryCleanupKeepsIgnoredOldFiles(t *testing.T) {
	f, r, _ := recoveryFixture(t)
	var d Descriptor
	if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
		t.Fatal(err)
	}
	head := continuationCommit(t, f, r.Tree, ".gitignore", "private-cache/\n")
	r.Head, r.Epoch = head, f.Job.LeaseEpoch
	d.HeadSHA = head
	if err := f.Executor.Store.Save(r); err != nil {
		t.Fatal(err)
	}
	w, held, err := f.Executor.openRequiredContinuationWorkspace(context.Background(), d, r, "main", func(context.Context) error { return nil })
	if err != nil || held != nil || w == nil {
		t.Fatalf("recovery: %v %+v", err, held)
	}
	old := r.Recovery.OldTree
	path := filepath.Join(old, "private-cache", "data")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	r.Stage, r.FinalReported = "done", true
	if err := f.Executor.Store.Save(r); err != nil {
		t.Fatal(err)
	}
	f.closed = true
	(&WorkspaceCleaner{Executor: f.Executor}).Cleanup(context.Background(), []string{r.Repo})
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "keep" {
		t.Fatalf("ignored file lost: %q %v", data, err)
	}
	if _, err := os.Stat(w.Tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clean recovery was not removed: %v", err)
	}
}

func TestWorkspaceRecoveryPendingApprovedHeadMismatch(t *testing.T) {
	f, original, head := recoveryFixture(t)
	lost := errors.New("lease lost")
	fence := func(context.Context) error {
		paths, err := filepath.Glob(filepath.Join(filepath.Dir(original.Tree), "job-1-recovery-*"))
		if err != nil {
			return err
		}
		if len(paths) > 0 {
			return lost
		}
		return nil
	}
	if _, err := f.Executor.Execute(context.Background(), f.Job, fence); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	saved, err := f.Executor.Store.Load(original.ID)
	if err != nil || saved.PendingRecovery == nil {
		t.Fatalf("pending: %+v %v", saved, err)
	}
	var d Descriptor
	if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
		t.Fatal(err)
	}
	d.PR, saved.PR = 1, 1
	generation, pr, verified := d.Generation, d.PR, true
	approved := f.git(original.Tree, "rev-parse", head+"^")
	p := finalApprovalPublication{Generation: &generation, Branch: d.Branch, PR: &pr, HeadSHA: approved, Verified: &verified}
	_, held, err := f.Executor.openFinalPublication(context.Background(), d, p, saved, "main", func(context.Context) error { return nil })
	if err != nil || held == nil || held.Status != "held" || held.HoldReason != "review_held" {
		t.Fatalf("approved mismatch: %+v %v", held, err)
	}
	if f.git(saved.PendingRecovery.Tree, "rev-parse", "HEAD") != head {
		t.Fatal("pending tree changed")
	}
}
