package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"issue-desk-worker/internal/intake"
	"issue-desk-worker/internal/journal"
)

func checkPrestartHold(t *testing.T, f *pipelineFixture, runs int) string {
	t.Helper()
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	var view struct {
		Error struct {
			Kind   string `json:"kind"`
			Reason string `json:"reason"`
		} `json:"lastExecutionError"`
	}
	if err != nil || state.Status != "held" || json.Unmarshal(state.View, &view) != nil || view.Error.Kind == "" || view.Error.Reason == "" {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	saved, err := f.Executor.Store.Load(f.Job.ID)
	if err != nil || saved != nil && saved.Runs != runs || saved == nil && runs != 0 {
		t.Fatalf("record=%+v err=%v", saved, err)
	}
	return view.Error.Reason
}

func TestPreStartErrorReturnsHeldState(t *testing.T) {
	f := newPipeline(t, "approve")
	f.GiteaOverride = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/repos/owner/project" {
			return false
		}
		io.WriteString(w, `{"default_branch":"main","empty":false,"permissions":{"push":false}}`)
		return true
	}
	checkPrestartHold(t, f, 0)
}

func TestRetryBasePrepareFailureHoldsStably(t *testing.T) {
	f := newPipeline(t, "approve")
	continuationWorkspace(t, f)
	var d Descriptor
	if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
		t.Fatal(err)
	}
	d.View["retryFromBase"] = encode(map[string]int{"generation": d.Generation})
	f.Job.Raw = encode(d)
	mirror := filepath.Join(f.Executor.Config.RuntimeDir, "control", "repos", "owner__project.git")
	f.git(f.root, "--git-dir", mirror, "branch", retryBaseBranch(d), "refs/remotes/origin/main")
	if err := f.Executor.Store.Save(&journal.Record{ID: 1, Repo: d.Repo, Issue: 7, Stage: "implement", Runs: 3}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		reason := checkPrestartHold(t, f, 3)
		if !strings.Contains(reason, "再試行のローカル枝が既に存在") {
			t.Fatalf("reason=%q", reason)
		}
	}
}

func TestOptionalContinuationOpenFailureReturnsError(t *testing.T) {
	f := newPipeline(t, "approve")
	continuationGitFailure(t, f, " fetch --prune origin ")
	a := runErrorResume(t, f)
	if a.errorReports != 1 || a.errorDetail["reason"] != "作業ツリーを開けません" || a.errorDetail["stage"] != "implement" {
		t.Fatalf("detail=%v reports=%d", a.errorDetail, a.errorReports)
	}
}

func TestOptionalContinuationConnectionFailureReturnsError(t *testing.T) {
	f := newPipeline(t, "approve")
	script := filepath.Join(f.root, "connection-failure-git")
	writeFixtureGit(t, script, "#!/bin/sh\ncase \" $* \" in\n *' fetch --prune origin '*) echo 'fatal: connection refused' >&2; exit 128;;\nesac\nexec /usr/bin/git \"$@\"\n")
	f.Executor.Config.Git = script
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err == nil || state.Status == "held" {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}

func TestOptionalContinuationDisconnectReturnsError(t *testing.T) {
	f := newPipeline(t, "approve")
	script := filepath.Join(f.root, "disconnect-git")
	writeFixtureGit(t, script, "#!/bin/sh\ncase \" $* \" in\n *' fetch --prune origin '*) echo 'fatal: fetch-pack: unexpected disconnect while reading sideband packet' >&2; exit 128;;\nesac\nexec /usr/bin/git \"$@\"\n")
	f.Executor.Config.Git = script
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err == nil || state.Status == "held" {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}

func TestOptionalContinuationEarlyEOFReturnsError(t *testing.T) {
	f := newPipeline(t, "approve")
	script := filepath.Join(f.root, "early-eof-git")
	writeFixtureGit(t, script, "#!/bin/sh\ncase \" $* \" in\n *' fetch --prune origin '*) echo 'fatal: early EOF' >&2; exit 128;;\nesac\nexec /usr/bin/git \"$@\"\n")
	f.Executor.Config.Git = script
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err == nil || state.Status == "held" {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}

func TestRetryBaseDiskFullHolds(t *testing.T) {
	f := newPipeline(t, "approve")
	continuationWorkspace(t, f)
	var d Descriptor
	if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
		t.Fatal(err)
	}
	d.View["retryFromBase"] = encode(map[string]int{"generation": d.Generation})
	f.Job.Raw = encode(d)
	script := filepath.Join(f.root, "disk-full-git")
	writeFixtureGit(t, script, "#!/bin/sh\ncase \" $* \" in\n *' fetch '* ) echo 'fatal: write error: No space left on device' >&2; exit 128;;\nesac\nexec /usr/bin/git \"$@\"\n")
	f.Executor.Config.Git = script
	checkPrestartHold(t, f, 0)
}

func TestPrestartHoldNotificationFailureRetriesAdmission(t *testing.T) {
	f := newPipeline(t, "approve")
	if err := f.Executor.Store.Save(&journal.Record{ID: 1, Repo: "owner/project", Issue: 7, Stage: "implement"}); err != nil {
		t.Fatal(err)
	}
	f.GiteaOverride = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/api/v1/repos/owner/project" {
			io.WriteString(w, `{"default_branch":"main","permissions":{"push":false}}`)
			return true
		}
		if strings.Contains(r.URL.Path, "/issues/7/comments") || strings.HasSuffix(r.URL.Path, "/issues/7/timeline") {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	checkPrestartHold(t, f, 0)
	f.GiteaOverride = nil
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil || state.Status == "held" || len(f.Calls) == 0 {
		t.Fatalf("state=%+v calls=%v err=%v", state, f.Calls, err)
	}
}

func TestPreStartUnclassifiedErrorHolds(t *testing.T) {
	f := newPipeline(t, "approve")
	var d Descriptor
	if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
		t.Fatal(err)
	}
	f.GiteaOverride = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.URL.Path, "/api/v1/repos/secret/unconfigured/") {
			io.WriteString(w, `[]`)
			return true
		}
		return false
	}
	d.Repo = "secret/unconfigured"
	f.Job.Raw = encode(d)
	if err := f.Executor.Store.Save(&journal.Record{ID: f.Job.ID, Repo: d.Repo, Issue: d.Issue, Runs: 3}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		reason := checkPrestartHold(t, f, 3)
		if !strings.Contains(reason, "リポジトリ設定を確認できません") || !strings.Contains(reason, "このPCの担当にないリポジトリです") || strings.Contains(reason, "secret") {
			t.Fatalf("reason=%q", reason)
		}
	}
}

func TestPreStartTransientErrorStaysError(t *testing.T) {
	for _, name := range []string{"transport", "deadline", "canceled"} {
		t.Run(name, func(t *testing.T) {
			f := newPipeline(t, "approve")
			ctx := context.Background()
			switch name {
			case "transport":
				f.server.Close()
			case "deadline":
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			state, err := f.Executor.Execute(ctx, f.Job, func(context.Context) error { return nil })
			if err == nil || state.Status == "held" {
				t.Fatalf("state=%+v err=%v", state, err)
			}
		})
	}
}

func TestPreStartErrorPreservesSavedResultAndTarget(t *testing.T) {
	for _, mode := range []string{"final", "target"} {
		t.Run(mode, func(t *testing.T) {
			f := newPipeline(t, "approve")
			var d Descriptor
			if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
				t.Fatal(err)
			}
			d.Repo = "unknown/project"
			f.Job.Raw = encode(d)
			record := &journal.Record{ID: d.ID, Repo: d.Repo, Issue: d.Issue, Runs: 3}
			if mode == "final" {
				record.FinalState = encode(intake.State{Status: "held", Result: encode(map[string]string{"summary": "saved"})})
			} else {
				record.Repo = "other/project"
			}
			if err := f.Executor.Store.Save(record); err != nil {
				t.Fatal(err)
			}
			before, err := f.Executor.Store.Load(d.ID)
			if err != nil {
				t.Fatal(err)
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err == nil || state.Status == "held" {
				t.Fatalf("state=%+v err=%v", state, err)
			}
			after, err := f.Executor.Store.Load(d.ID)
			if err != nil || !bytes.Equal(encode(before), encode(after)) {
				t.Fatalf("journal changed: %+v err=%v", after, err)
			}
		})
	}
}
