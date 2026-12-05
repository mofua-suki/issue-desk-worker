package execution

import (
	"context"
	"errors"
	"issue-desk-worker/internal/gitwork"
	"issue-desk-worker/internal/journal"
)

// PrestartError associates an admission failure with a fixed, safe operation label.
type PrestartError struct {
	Err    error
	Reason string
}

func (e *PrestartError) Error() string { return e.Err.Error() }
func (e *PrestartError) Unwrap() error { return e.Err }

func safePrestartReason(reason string) string {
	switch reason {
	case "実行指示を読み込めません", "リポジトリ設定を確認できません", "保存済み仕事を読み込めません", "リポジトリを読み込めません", "Issueを読み込めません", "完了記録を読み込めません", "保存済み公開を確認できません":
		return reason
	}
	return ""
}

func prestartError(err error, reason string) error {
	if err == nil {
		return nil
	}
	return &PrestartError{Err: err, Reason: reason}
}

// ExecutionError retains the original error and the current execution record.
type ExecutionError struct {
	Err        error
	Stage      string
	safeReason string
}

// workspaceOpenError marks an infrastructure failure without exposing its text.
type workspaceOpenError struct{ error }

func (e workspaceOpenError) Unwrap() error { return e.error }

func (e *ExecutionError) Error() string          { return e.Err.Error() }
func (e *ExecutionError) Unwrap() error          { return e.Err }
func (e *ExecutionError) ExecutionStage() string { return e.Stage }

// SafeExecutionReason permits fixed messages and diagnostics sanitized by the executor.
func (e *ExecutionError) SafeExecutionReason() string {
	// The stage and the redacted, bounded fsck tail come from gitwork; neither holds a URL or credential.
	var mirror *gitwork.MirrorFailure
	detail := ""
	if errors.As(e.Err, &mirror) {
		detail = redactKnown(mirror.Detail())
	}
	if errors.Is(e.Err, gitwork.ErrMirrorCorrupt) {
		return gitwork.ErrMirrorCorrupt.Error() + detail
	}
	if errors.Is(e.Err, gitwork.ErrMirrorUnidentified) {
		return gitwork.ErrMirrorUnidentified.Error() + detail
	}
	if e.safeReason != "" {
		return e.safeReason
	}
	var workspace workspaceOpenError
	if errors.As(e.Err, &workspace) {
		return "作業ツリーを開けません"
	}
	var prestart *PrestartError
	if errors.As(e.Err, &prestart) && prestart != nil {
		return safePrestartReason(prestart.Reason)
	}
	if push, ok := e.Err.(*gitwork.PushError); ok {
		switch push.Error() {
		case gitwork.PushBranchReason, gitwork.PushAuthReason, gitwork.PushHookReason, gitwork.PushConnectionReason, gitwork.PushOtherReason:
			return push.Error()
		}
	}
	for _, reason := range publicationErrors {
		if e.Err.Error() == reason.Error() {
			return reason.Error()
		}
	}
	return ""
}

type failureRecordKey struct{}
type failureRecord struct {
	record     *journal.Record
	started    bool
	generation int
	epoch      int64
}

func trackFailureRecord(ctx context.Context, r *journal.Record) {
	if tracker, ok := ctx.Value(failureRecordKey{}).(*failureRecord); ok {
		if !tracker.started && r != nil {
			r.StartStageTiming(tracker.generation, tracker.epoch)
			tracker.started = true
		}
		tracker.record = r
	}
}
func failureStage(r *journal.Record) string {
	if r == nil {
		return ""
	}
	switch r.Stage {
	case "implement", "implement_report", "test", "test_report", "review", "publish", "merge", "deploy", "done", "held", "failed", "stopped":
		return r.Stage
	}
	return ""
}
