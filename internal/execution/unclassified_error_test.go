package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"issue-desk-worker/internal/intake"
	workerruntime "issue-desk-worker/internal/runtime"
)

type diagnosticRunnerAPI struct {
	assignment intake.Assignment
	delivered  atomic.Bool
	states     chan intake.State
}

func (a *diagnosticRunnerAPI) Config(context.Context) (intake.ConfigSnapshot, error) {
	return intake.ConfigSnapshot{}, nil
}
func (a *diagnosticRunnerAPI) Heartbeat(context.Context, intake.HostStatus) error { return nil }
func (a *diagnosticRunnerAPI) Next(context.Context, int) (intake.Assignment, error) {
	if a.delivered.Swap(true) {
		return intake.Assignment{}, nil
	}
	return a.assignment, nil
}
func (a *diagnosticRunnerAPI) Renew(context.Context, int64, int64) (intake.Assignment, error) {
	return a.assignment, nil
}
func (a *diagnosticRunnerAPI) State(_ context.Context, _ int64, _ int64, state intake.State) error {
	a.states <- state
	return nil
}

type diagnosticRunnerExecutor struct {
	executor *Executor
	errors   chan error
}

func (e diagnosticRunnerExecutor) Ready() bool { return true }
func (e diagnosticRunnerExecutor) Execute(ctx context.Context, job intake.Job, fence func(context.Context) error) (intake.State, error) {
	state, err := e.executor.Execute(ctx, job, fence)
	e.errors <- err
	return state, err
}

func TestUnclassifiedExecutionErrorRepeatHolds(t *testing.T) {
	f := newPipeline(t, "approve")
	continuationWorkspace(t, f)
	var d Descriptor
	if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
		t.Fatal(err)
	}
	d.View["retryFromBase"] = encode(map[string]int{"generation": d.Generation})
	f.Job.Raw = encode(d)
	script := filepath.Join(f.root, "failed-git")
	writeFixtureGit(t, script, "#!/bin/sh\ncase \" $* \" in\n *' fetch '* ) printf '%s\\n' \"fatal: repository is broken https://user:password@example.invalid/"+strings.Repeat("a", 350)+"?token='private-value'&other=\\\"double-secret\\\" idk_sensitivecredential\" >&2; exit 128;;\nesac\nexec /usr/bin/git \"$@\"\n")
	f.Executor.Config.Git = script
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	run := func() (intake.State, error) {
		job := f.Job
		api := &diagnosticRunnerAPI{assignment: intake.Assignment{Job: &job, Lease: &intake.Lease{Epoch: job.LeaseEpoch, ExpiresAt: time.Now().Add(time.Minute)}}, states: make(chan intake.State, 1)}
		executor := diagnosticRunnerExecutor{executor: f.Executor, errors: make(chan error, 1)}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- (workerruntime.Runner{API: api, Executor: executor, Capacity: 1, RenewInterval: time.Hour}).Run(ctx)
		}()
		state := <-api.states
		err := <-executor.errors
		cancel()
		<-done
		return state, err
	}
	state, err := run()
	var diagnostic *ExecutionError
	if err == nil || state.Status != "running" || !errors.As(err, &diagnostic) || diagnostic.ExecutionStage() != "implement" || !strings.Contains(diagnostic.SafeExecutionReason(), "実行したGit操作（") {
		t.Fatalf("first state=%+v diagnostic=%+v err=%v", state, diagnostic, err)
	}
	first := diagnostic.SafeExecutionReason()
	var firstView struct {
		Error map[string]string `json:"lastExecutionError"`
	}
	if json.Unmarshal(state.View, &firstView) != nil || firstView.Error["stage"] != "implement" || firstView.Error["reason"] != first || !strings.Contains(logs.String(), `stage="implement"`) || !strings.Contains(logs.String(), "execution_reason=") {
		t.Fatalf("first report=%s log=%s", state.View, logs.String())
	}
	if len([]rune(first)) > 300 {
		t.Fatalf("unsafe diagnostic: %q", first)
	}
	for _, secret := range []string{"password", "idk_sensitivecredential", "private-value", "double-secret"} {
		if strings.Contains(first+logs.String()+string(state.View)+string(state.Result), secret) {
			t.Fatalf("first report exposed a credential")
		}
	}
	logs.Reset()
	f.Job.LeaseEpoch++
	state, err = run()
	var view struct {
		Error struct {
			Stage  string `json:"stage"`
			Reason string `json:"reason"`
		} `json:"lastExecutionError"`
	}
	if err != nil || state.Status != "held" || state.HoldReason != "review_held" || json.Unmarshal(state.View, &view) != nil || view.Error.Stage != "implement" || view.Error.Reason != first {
		t.Fatalf("second state=%+v view=%+v err=%v", state, view, err)
	}
	if !strings.Contains(logs.String(), `stage="implement"`) || !strings.Contains(logs.String(), "execution_reason=") {
		t.Fatalf("log=%q", logs.String())
	}
	for _, secret := range []string{"password", "idk_sensitivecredential", "private-value", "double-secret"} {
		if strings.Contains(logs.String()+string(state.View)+string(state.Result)+state.HoldReason, secret) {
			t.Fatalf("held report exposed a credential")
		}
	}
}

func TestUnclassifiedExecutionErrorInterruptedByTransient(t *testing.T) {
	f := newPipeline(t, "approve")
	continuationWorkspace(t, f)
	var d Descriptor
	if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
		t.Fatal(err)
	}
	d.View["retryFromBase"] = encode(map[string]int{"generation": d.Generation})
	f.Job.Raw = encode(d)
	script := filepath.Join(f.root, "failed-git")
	f.Executor.Config.Git = script
	fence := func(context.Context) error { return nil }
	writeFailure := func(message string) {
		writeFixtureGit(t, script, "#!/bin/sh\ncase \" $* \" in\n *' fetch '* ) echo '"+message+"' >&2; exit 128;;\nesac\nexec /usr/bin/git \"$@\"\n")
	}
	for _, message := range []string{"fatal: repository is broken", "fatal: connection refused", "fatal: repository is broken"} {
		writeFailure(message)
		state, err := f.Executor.Execute(context.Background(), f.Job, fence)
		if err == nil || state.Status == "held" {
			t.Fatalf("message=%q state=%+v err=%v", message, state, err)
		}
		f.Job.LeaseEpoch++
	}
}

func TestUnclassifiedExecutionErrorDoesNotRetryFailedFence(t *testing.T) {
	f := newPipeline(t, "approve")
	continuationWorkspace(t, f)
	var d Descriptor
	if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
		t.Fatal(err)
	}
	d.View["retryFromBase"] = encode(map[string]int{"generation": d.Generation})
	f.Job.Raw = encode(d)
	script := filepath.Join(f.root, "failed-git")
	writeFixtureGit(t, script, "#!/bin/sh\ncase \" $* \" in\n *' fetch '* ) echo 'fatal: repository is broken' >&2; exit 128;;\nesac\nexec /usr/bin/git \"$@\"\n")
	f.Executor.Config.Git = script
	lost := errors.New("ownership unavailable")
	fences := 0
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error {
		fences++
		if fences == 1 {
			return lost
		}
		return nil
	})
	if !errors.Is(err, lost) || state.Status == "held" || fences != 1 {
		t.Fatalf("state=%+v err=%v fence calls=%d", state, err, fences)
	}
	f.Job.LeaseEpoch++
	state, err = f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	var diagnostic *ExecutionError
	if err == nil || state.Status == "held" || !errors.As(err, &diagnostic) || diagnostic.SafeExecutionReason() == "" {
		t.Fatalf("first actual failure: state=%+v err=%v", state, err)
	}
}
