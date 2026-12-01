package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"

	"issue-desk-worker/internal/atomicfile"
	"issue-desk-worker/internal/gitea"
	"issue-desk-worker/internal/intake"
	"issue-desk-worker/internal/providers"
)

type unclassifiedRecord struct {
	Fingerprint string `json:"fingerprint"`
	Epoch       int64  `json:"epoch"`
}

// unclassifiedOutcome keeps only a fingerprint locally, never the diagnostic text.
// A different outcome replaces the previous fingerprint, so only consecutive
// failures of the same job and generation can trigger a hold.
func (e *Executor) unclassifiedOutcome(ctx context.Context, job intake.Job, d Descriptor, tracker *failureRecord, fence func(context.Context) error, state intake.State, err error) (intake.State, error) {
	if e.Store == nil || job.ID < 1 || d.ID != job.ID || d.Issue < 1 || job.LeaseEpoch < 1 || ctx.Err() != nil {
		return state, err
	}
	var api *intake.APIError
	var gitAPI *gitea.Error
	var network *net.OpError
	var path *os.PathError
	var link *os.LinkError
	var syscall *os.SyscallError
	var report *providers.ReportOnlyError
	var limit *providers.UsageLimit
	candidate := err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, intake.ErrJobReleased) && !errors.Is(err, gitea.ErrUnreachable) && !errors.As(err, &api) && !errors.As(err, &gitAPI) && !errors.As(err, &network) && !errors.As(err, &path) && !errors.As(err, &link) && !errors.As(err, &syscall) && !errors.As(err, &report) && !errors.As(err, &limit) && intake.TemporaryFailureReason(err) == "" && !transientGitFailure(err)
	stage := failureStage(tracker.record)
	if stage == "" {
		stage = "implement"
	}
	if candidate && (&ExecutionError{Err: err, Stage: stage}).SafeExecutionReason() != "" {
		candidate = false
	}
	filename := filepath.Join(e.Store.Root, "state", fmt.Sprintf("unclassified-%d.json", job.ID))
	if !candidate {
		// Do not mutate local state after lease loss. A later epoch must not see a
		// stale fingerprint as consecutive when a different outcome was observed.
		if _, statErr := os.Stat(filename); statErr == nil && ctx.Err() == nil && fence(ctx) == nil {
			_ = os.Remove(filename)
		}
		return state, err
	}
	reason := clip(e.prestartReason("実行に失敗しました", err), 300)
	diagnostic := &ExecutionError{Err: err, Stage: stage, safeReason: reason}
	// A diagnostic must not replace a final result or be held against a
	// descriptor that disagrees with the local journal.
	record, loadErr := e.Store.Load(job.ID)
	if loadErr != nil || record != nil && (record.Repo != d.Repo || record.Issue != d.Issue || hasJSON(record.FinalState)) {
		return state, diagnostic
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d\x00%s\x00%s", d.Repo, d.Issue, d.Generation, stage, reason)))
	fingerprint := hex.EncodeToString(sum[:])
	if fenceErr := fence(ctx); fenceErr != nil {
		return intake.State{}, fenceErr
	}
	var previous unclassifiedRecord
	data, readErr := os.ReadFile(filename)
	if readErr == nil {
		_ = json.Unmarshal(data, &previous)
	}
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return state, diagnostic
	}
	if previous.Fingerprint == fingerprint && previous.Epoch == job.LeaseEpoch-1 {
		held, holdErr := executionHold(ctx, fence, err, stage, reason)
		if holdErr == nil {
			log.Printf("scheduler job=%d event=execution_error reason=execution_error stage=%q execution_reason=%q", job.ID, stage, reason)
		}
		return held, holdErr
	}
	data, _ = json.Marshal(unclassifiedRecord{Fingerprint: fingerprint, Epoch: job.LeaseEpoch})
	if writeErr := atomicfile.Write(filename, ".unclassified-*.tmp", 0600, true, data, nil); writeErr != nil {
		log.Printf("scheduler job=%d event=execution_diagnostic_persist_failed", job.ID)
	}
	return state, diagnostic
}
