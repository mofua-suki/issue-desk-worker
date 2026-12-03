package execution

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	"issue-desk-worker/internal/journal"
)

var fixedTestEnvironmentPattern = regexp.MustCompile(`(?im)^(?:no space left on device|disk quota exceeded|[^\r\n]*: (?:no space left on device|disk quota exceeded))$`)

func fixedTestEnvironmentDiagnostic(detail string) bool {
	return fixedTestEnvironmentPattern.MatchString(detail)
}

func (e *Executor) publishFixedTest(ctx context.Context, d Descriptor, repo Repository, r *journal.Record, prepare ...func() error) (TestResult, error) {
	result, err := e.fixedTest(ctx, repo, r, prepare...)
	if err != nil {
		return result, err
	}
	if err := e.checkpoint(ctx, d, r, "test"); err != nil {
		return result, err
	}
	return result, nil
}

func carryFixedTestRuns(r *journal.Record, d Descriptor) {
	var result struct {
		FixedTestRuns []journal.FixedTestRun `json:"fixedTestRuns"`
	}
	_ = json.Unmarshal(d.Result, &result)
	sources := [][]journal.FixedTestRun{r.FixedTestRuns, field[[]journal.FixedTestRun](d.View, "fixedTestRuns"), result.FixedTestRuns}
	seen := make(map[int]bool)
	var runs []journal.FixedTestRun
	for _, source := range sources {
		for _, run := range source {
			if run.Attempt > 0 && !seen[run.Attempt] {
				seen[run.Attempt] = true
				runs = append(runs, run)
			}
		}
	}
	r.FixedTestRuns = runs
}

func (e *Executor) recordFixedTestRun(r *journal.Record, started, finished time.Time, result TestResult) error {
	const slots = 1 << 20
	const maxEpoch = (1 << 33) - 1
	if r.Epoch < 0 || r.Epoch > maxEpoch {
		return fmt.Errorf("fixed test epoch out of range: %d", r.Epoch)
	}
	base := r.Epoch * slots
	var sequence int64 = 1
	for _, run := range r.FixedTestRuns {
		n := int64(run.Attempt) - base
		if n >= sequence && n < slots {
			sequence = n + 1
		}
	}
	if sequence >= slots {
		return fmt.Errorf("fixed test attempt range exhausted for epoch %d", r.Epoch)
	}
	number := int(base + sequence)
	outcome, failures := "failed", 1
	if result.Passed {
		outcome, failures = "passed", 0
	} else if result.Unavailable || result.attemptEnvironmentFailure || result.Observation == nil || result.Observation["environmentFailure"] != nil {
		outcome, failures = "env_error", 0
	}
	r.FixedTestRuns = append(r.FixedTestRuns, journal.FixedTestRun{Attempt: number, StartedAt: started, FinishedAt: finished, Result: outcome, Failures: failures})
	if e.Store != nil || e.stageStore != nil {
		return e.saveStage(r)
	}
	return nil
}
