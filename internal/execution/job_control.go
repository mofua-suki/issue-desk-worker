package execution

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"issue-desk-worker/internal/gitea"
	"issue-desk-worker/internal/gitwork"
	"issue-desk-worker/internal/intake"
	"issue-desk-worker/internal/journal"
	"issue-desk-worker/internal/process"
)

// prestartHold leaves the journal untouched so a later delivery can retry the
// same admission. Exposed error details must be redacted before this call.
type prestartHoldKey struct{}
type prestartHoldInfo struct{ reason string }

func (e *Executor) prestartReason(label string, cause error) string {
	message := process.HideURLQuery(cause.Error())
	detail := strings.Join(strings.Fields(e.redact(process.HideURLCredentials(message))), " ")
	if detail == "" || detail == label {
		return label
	}
	return label + ": " + clip(detail, 300)
}

func transientGitFailure(err error) bool {
	message := strings.ToLower(err.Error())
	for _, text := range []string{"could not resolve host", "could not resolve proxy", "connection refused", "connection timed out", "connection reset", "network is unreachable", "network unreachable", "no route to host", "unable to access", "remote end hung up", "unexpected disconnect", "early eof", "the requested url returned error: 5", "operation timed out"} {
		if strings.Contains(message, text) {
			return true
		}
	}
	return false
}

func prestartHold(ctx context.Context, fence func(context.Context) error, cause error, reason string) (intake.State, error) {
	return executionHold(ctx, fence, cause, "implement", reason)
}

func executionHold(ctx context.Context, fence func(context.Context) error, cause error, stage, reason string) (intake.State, error) {
	var network *net.OpError
	var api *intake.APIError
	if ctx.Err() != nil {
		return intake.State{}, ctx.Err()
	}
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, intake.ErrJobReleased) || errors.Is(cause, gitea.ErrUnreachable) || errors.As(cause, &network) || errors.As(cause, &api) || intake.TemporaryFailureReason(cause) != "" {
		return intake.State{}, cause
	}
	if err := fence(ctx); err != nil {
		return intake.State{}, err
	}
	if held, ok := ctx.Value(prestartHoldKey{}).(*prestartHoldInfo); ok {
		held.reason = reason
	}
	return intake.State{Status: "held", HoldReason: "review_held", View: encode(map[string]any{"lastExecutionError": map[string]string{"kind": "execution_error", "stage": stage, "reason": reason, "at": time.Now().UTC().Format(time.RFC3339)}}), Result: encode(map[string]any{"status": "held", "summary": reason})}, nil
}

// This file runs one leased job and keeps the controls that stop or
// interrupt it. Command polling (command_poll.go) only finds a job's control
// and signals it; the job itself reports the result.

type control struct {
	mu           sync.Mutex
	epoch        int64
	cancel       context.CancelFunc
	reason       string
	ids          []string
	mergeStarted bool
}

// jobControls are the controls of the jobs this Executor is running, by job ID.
type jobControls struct {
	mu   sync.Mutex
	byID map[int64]*control
}

func (c *jobControls) add(id int64, active *control) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byID == nil {
		c.byID = map[int64]*control{}
	}
	c.byID[id] = active
}

func (c *jobControls) remove(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.byID, id)
}

func (c *jobControls) get(id int64) *control {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byID[id]
}

func (c *jobControls) ids() []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := make([]int64, 0, len(c.byID))
	for id := range c.byID {
		ids = append(ids, id)
	}
	return ids
}

func (e *Executor) Execute(ctx context.Context, job intake.Job, fence func(context.Context) error) (result intake.State, returned error) {
	// A fence failure can carry an arbitrary error. Remember its origin instead
	// of attempting to classify it as an execution failure at the exit.
	var fenceFailed atomic.Bool
	checkFence := fence
	fence = func(ctx context.Context) error {
		err := checkFence(ctx)
		if err != nil {
			fenceFailed.Store(true)
		}
		return err
	}
	var descriptor Descriptor
	_ = json.Unmarshal(job.Raw, &descriptor)
	tracker := &failureRecord{generation: descriptor.Generation, epoch: job.LeaseEpoch}
	ctx = context.WithValue(ctx, failureRecordKey{}, tracker)
	prestart := &prestartHoldInfo{}
	ctx = context.WithValue(ctx, prestartHoldKey{}, prestart)
	defer func() {
		if !fenceFailed.Load() {
			result, returned = e.unclassifiedOutcome(ctx, job, descriptor, tracker, fence, result, returned)
		}
		if returned != nil {
			var diagnostic *ExecutionError
			if !errors.As(returned, &diagnostic) {
				stage := failureStage(tracker.record)
				var workspace workspaceOpenError
				if stage == "" && errors.As(returned, &workspace) {
					stage = "implement"
				}
				returned = &ExecutionError{Err: returned, Stage: stage}
			}
		}
	}()
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	active := &control{epoch: job.LeaseEpoch, cancel: cancel}
	e.controls.add(job.ID, active)
	defer e.controls.remove(job.ID)
	state, err := e.execute(workCtx, job, fence)
	if errors.Is(err, intake.ErrJobReleased) {
		return state, err
	}
	if ctx.Err() != nil {
		return state, ctx.Err()
	}
	active.mu.Lock()
	reason := active.reason
	ids := append([]string{}, active.ids...)
	active.mu.Unlock()
	if reason == "" {
		var admission *PrestartError
		var giteaError *gitea.Error
		var workspace workspaceOpenError
		if errors.As(err, &workspace) {
			// Opening failures are reported by runtime with their original kind.
		} else if errors.Is(err, gitwork.ErrMirrorCorrupt) {
			record, loadErr := e.Store.Load(job.ID)
			protected := loadErr == nil && record != nil && (record.Repo != descriptor.Repo || record.Issue != descriptor.Issue || hasJSON(record.FinalState))
			if !protected {
				state, err = prestartHold(workCtx, fence, err, e.prestartReason("制御用リポジトリの破損", err))
			}
		} else if errors.As(err, &admission) && admission != nil && !errors.As(err, &giteaError) {
			// Never replace a saved final result or report against a different target.
			record, loadErr := e.Store.Load(job.ID)
			protected := loadErr == nil && record != nil && (record.Repo != descriptor.Repo || record.Issue != descriptor.Issue || hasJSON(record.FinalState))
			if label := safePrestartReason(admission.Reason); label != "" && !protected {
				state, err = prestartHold(workCtx, fence, err, e.prestartReason(label, err))
			}
		}
	}
	if prestart.reason != "" && reason == "" {
		log.Printf("scheduler job=%d event=execution_error reason=execution_error stage=%q execution_reason=%q", job.ID, "implement", prestart.reason)
	}
	if reason != "" {
		r, loadErr := e.Store.Load(job.ID)
		if loadErr != nil {
			return intake.State{}, loadErr
		}
		if r == nil {
			r = &journal.Record{ID: job.ID, Epoch: job.LeaseEpoch, Repo: job.Repo, Issue: descriptor.Issue, Generation: descriptor.Generation, Stage: "stopped"}
			if reason == "stop" && descriptor.Generation == 0 && job.LeaseEpoch == 1 && e.Config.Host != "" && descriptor.Branch == "" && descriptor.HeadSHA == "" && descriptor.PR == 0 && !hasJSON(descriptor.Result) && !hasJSON(descriptor.View["workerExecution"]) {
				r.StoppedBeforeStart = true
				observeStartHistory(r, descriptor.Generation, job.LeaseEpoch, e.Config.Host, true)
			}
		}
		trackFailureRecord(ctx, r)
		status := "stopped"
		summary := "受付の停止指示を反映しました"
		if reason == "instruction" {
			status = "queued"
			summary = "追加指示を反映するため実行を中断し、保存した工程から再開します"
			r.Stage = "implement"
			r.ReviewBaseline = nil
			r.CarriedHeldReview = nil
			r.ReviewSkipped = false
			keepPreviousResults(r)
			r.Result = nil
			r.Review = nil
			r.Test = nil
		}
		state, err = e.finish(r, status, "", summary, nil)
		if err == nil && reason == "instruction" {
			r.Stage = "implement"
			err = e.Store.Save(r)
		}
		for _, id := range ids {
			// Remember the command before acking, so a poll that runs while
			// the ack is in flight already reports it as handled.
			e.commands.handled.add(id)
			if e.ackCommand(ctx, id, map[string]any{"handled": true}) == nil {
				e.commands.handled.remove(id)
			}
		}
	}
	if err == nil && state.Status != "running" {
		record, loadErr := e.Store.Load(job.ID)
		if loadErr != nil {
			if prestart.reason != "" && reason == "" {
				return state, nil
			}
			return state, loadErr
		}
		if record != nil {
			trackFailureRecord(ctx, record)
			state, err = e.resultNotice(ctx, record, job.LeaseEpoch, state, prestart.reason != "" && reason == "")
		}
	}
	return state, err
}

func (e *Executor) markMergeStarted(id int64) error {
	active := e.controls.get(id)
	if active == nil {
		return nil
	}
	active.mu.Lock()
	defer active.mu.Unlock()
	if active.reason != "" {
		return context.Canceled
	}
	active.mergeStarted = true
	return nil
}
