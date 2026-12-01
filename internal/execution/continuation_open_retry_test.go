package execution

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"issue-desk-worker/internal/journal"
)

func continuationRetryFixture(t *testing.T) (*pipelineFixture, *journal.Record) {
	t.Helper()
	f := newPipeline(t, "approve")
	w := continuationWorkspace(t, f)
	head := f.git(w.Tree, "rev-parse", "HEAD")
	d := continuationDescriptor(t, f, head)
	f.Job.Raw = encode(d)
	r := &journal.Record{ID: 1, Repo: d.Repo, Issue: 7, Stage: "implement", Branch: f.Branch, Runs: 3, Head: head}
	if err := f.Executor.Store.Save(r); err != nil {
		t.Fatal(err)
	}
	return f, r
}

func TestContinuationOpenRetriesTransientFetch(t *testing.T) {
	f, _ := continuationRetryFixture(t)
	f.AllowUsage = true
	marker := filepath.Join(f.root, "fetch-failed")
	script := filepath.Join(f.root, "git-once")
	writeFixtureGit(t, script, fmt.Sprintf("#!/bin/sh\ncase \" $* \" in\n *' fetch --prune origin '*) if [ ! -f '%s' ]; then touch '%s'; exit 1; fi;;\nesac\nexec /usr/bin/git \"$@\"\n", marker, marker))
	f.Executor.Config.Git = script
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil || state.Status == "held" || len(f.Calls) == 0 {
		t.Fatalf("state=%+v calls=%v err=%v", state, f.Calls, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal(err)
	}
}
