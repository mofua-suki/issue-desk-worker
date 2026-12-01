package execution

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkspaceRecoveryReportsInfrastructureFailure(t *testing.T) {
	for _, mode := range []string{"filesystem", "git"} {
		t.Run(mode, func(t *testing.T) {
			f, before := continuationRetryFixture(t)
			before.Result = encode(map[string]string{"summary": "保存済み結果"})
			if err := f.Executor.Store.Save(before); err != nil {
				t.Fatal(err)
			}
			const secret = "untrusted-workspace-secret"
			if mode == "filesystem" {
				path := filepath.Join(f.root, "blocked-runtime")
				if err := os.MkdirAll(filepath.Join(path, "control"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "control", "repos"), []byte("block"), 0600); err != nil {
					t.Fatal(err)
				}
				f.Executor.Config.RuntimeDir = path
			} else {
				script := filepath.Join(f.root, "git-failure")
				writeFixtureGit(t, script, "#!/bin/sh\ncase \" $* \" in\n *' fetch --prune origin '*) echo '"+secret+"' >&2; exit 1;;\nesac\nexec /usr/bin/git \"$@\"\n")
				f.Executor.Config.Git = script
			}
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(old)
			for epoch := int64(1); epoch <= 3; epoch++ {
				f.Job.LeaseEpoch = epoch
				f.CurrentLeaseEpoch = epoch
				a := runErrorResume(t, f)
				want := "filesystem_error"
				if mode == "git" {
					want = "execution_error"
				}
				if a.errorReports != 1 || a.states != 1 || a.errorKind != want || a.errorDetail["stage"] != "implement" || a.errorDetail["reason"] != "作業ツリーを開けません" {
					t.Fatalf("epoch %d: %#v states=%d reports=%d received=%+v logs=%s", epoch, a.errorDetail, a.states, a.errorReports, f.ReceivedStates, logs.String())
				}
				at, err := time.Parse(time.RFC3339, a.errorDetail["at"])
				if err != nil || at.Location() != time.UTC {
					t.Fatalf("invalid UTC time %q", a.errorDetail["at"])
				}
				saved, err := f.Executor.Store.Load(f.Job.ID)
				if err != nil || saved.Runs != before.Runs || !bytes.Equal(saved.Result, before.Result) || hasJSON(saved.FinalState) {
					t.Fatalf("saved result changed: %+v %v", saved, err)
				}
			}
			if strings.Contains(logs.String(), secret) {
				t.Fatal("untrusted diagnostic leaked")
			}
		})
	}
}
