package execution

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"issue-desk-worker/internal/jobspec"
	"issue-desk-worker/internal/journal"
)

func attemptFixture(t *testing.T) (*pipelineFixture, *journal.Record) {
	t.Helper()
	f := newPipeline(t, "approve")
	dir := t.TempDir()
	sandbox := filepath.Join(dir, "sandbox")
	if err := os.WriteFile(sandbox, []byte("#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	f.Executor.Config.Codex = sandbox
	return f, &journal.Record{ID: 1, Epoch: 3, Tree: dir, Stage: "test", Result: json.RawMessage(`{}`)}
}
func runAttempt(t *testing.T, f *pipelineFixture, r *journal.Record, script string) {
	t.Helper()
	if _, err := f.Executor.fixedTest(context.Background(), Repository{TestCommand: []string{"/bin/sh", "-c", script}, TestTimeoutSeconds: 10}, r); err != nil {
		t.Fatal(err)
	}
}
func sentAttempts(t *testing.T, f *pipelineFixture, r *journal.Record) []journal.FixedTestRun {
	t.Helper()
	if err := f.Executor.checkpoint(context.Background(), Descriptor{Descriptor: jobspec.Descriptor{ID: 1}}, r, "test"); err != nil {
		t.Fatal(err)
	}
	var view struct {
		Runs []journal.FixedTestRun `json:"fixedTestRuns"`
	}
	if err := json.Unmarshal(f.ReceivedStates[len(f.ReceivedStates)-1].View, &view); err != nil {
		t.Fatal(err)
	}
	return view.Runs
}

// The child records wall-clock time rather than relying on filesystem mtime precision.
func attemptTimeMarker(t *testing.T) string {
	t.Helper()
	for i, arg := range os.Args {
		if arg == "--attempt-time-marker" && i+1 < len(os.Args) {
			if err := os.WriteFile(os.Args[i+1], []byte(time.Now().UTC().Format(time.RFC3339Nano)), 0600); err != nil {
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return shellArg(exe) + " -test.run=" + shellArg("^"+t.Name()+"$") + " -- --attempt-time-marker "
}

func readAttemptTime(t *testing.T, dir, name string) time.Time {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	value, err := time.Parse(time.RFC3339Nano, string(data))
	if err != nil {
		t.Fatal(err)
	}
	return value
}
func TestFixedTestAttemptsSent(t *testing.T) {
	f, r := attemptFixture(t)
	for _, cmd := range []string{"exit 1", "exit 1", "exit 0"} {
		runAttempt(t, f, r, cmd)
	}
	runs := sentAttempts(t, f, r)
	if len(runs) != 3 {
		t.Fatalf("runs=%+v", runs)
	}
	for i, run := range runs {
		want, failures := "failed", 1
		if i == 2 {
			want, failures = "passed", 0
		}
		if run.Attempt <= 0 || (i > 0 && run.Attempt == runs[i-1].Attempt) || (i == 2 && run.Attempt == runs[0].Attempt) || run.Result != want || run.Failures != failures || run.StartedAt.IsZero() || run.FinishedAt.Before(run.StartedAt) {
			t.Fatalf("run=%+v", run)
		}
	}
}

func TestFixedTestAttemptTimesExcludePreparation(t *testing.T) {
	marker := attemptTimeMarker(t)
	f, r := attemptFixture(t)
	repo := Repository{
		FormatCommand:      []string{"/bin/sh", "-c", "sleep 0.3; " + marker + "prep-end"},
		TestCommand:        []string{"/bin/sh", "-c", marker + "test-start; sleep 0.2; " + marker + "test-end"},
		TestTimeoutSeconds: 10,
	}
	result, err := f.Executor.publishFixedTest(context.Background(), Descriptor{Descriptor: jobspec.Descriptor{ID: 1}}, repo, r)
	if err != nil || !result.Passed {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	after := time.Now()
	prepEnd, testStart, testEnd := readAttemptTime(t, r.Tree, "prep-end"), readAttemptTime(t, r.Tree, "test-start"), readAttemptTime(t, r.Tree, "test-end")
	var view struct {
		Runs []journal.FixedTestRun `json:"fixedTestRuns"`
	}
	if err := json.Unmarshal(f.ReceivedStates[len(f.ReceivedStates)-1].View, &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Runs) != 1 {
		t.Fatalf("runs=%+v", view.Runs)
	}
	run := view.Runs[0]
	if run.StartedAt.Before(prepEnd) || run.StartedAt.After(testStart) || run.FinishedAt.Before(testEnd) || run.FinishedAt.After(after) {
		t.Fatalf("prep end=%v command start=%v command end=%v sent=%+v after=%v", prepEnd, testStart, testEnd, run, after)
	}
	if result.Diagnostic == nil || run.StartedAt.Format(time.RFC3339Nano) != result.Diagnostic.Started || run.FinishedAt.Format(time.RFC3339Nano) != result.Diagnostic.Finished {
		t.Fatalf("sent=%+v diagnostic=%+v", run, result.Diagnostic)
	}
}

func TestFixedTestAttemptStartsAfterBrowserProbe(t *testing.T) {
	marker := attemptTimeMarker(t)
	f, r := attemptFixture(t)
	r.Repo = "mofua-suki/issue-desk-intake"
	probe := filepath.Join(r.Tree, "chromium")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\nsleep 0.3\n"+marker+"probe-end\n"), 0700); err != nil {
		t.Fatal(err)
	}
	f.Executor.browserTools = func() (string, string) { return "/bin/sh", probe }
	runAttempt(t, f, r, marker+"test-start")
	runs := sentAttempts(t, f, r)
	if len(runs) != 1 {
		t.Fatalf("runs=%+v", runs)
	}
	probeEnd, testStart := readAttemptTime(t, r.Tree, "probe-end"), readAttemptTime(t, r.Tree, "test-start")
	if runs[0].StartedAt.Before(probeEnd) || runs[0].StartedAt.After(testStart) {
		t.Fatalf("probe end=%v test start=%v sent=%+v", probeEnd, testStart, runs[0])
	}
}
func TestFixedTestAttemptReplay(t *testing.T) {
	f, r := attemptFixture(t)
	for _, cmd := range []string{"exit 1", "exit 1", "exit 0"} {
		runAttempt(t, f, r, cmd)
	}
	first := sentAttempts(t, f, r)
	saved, err := f.Executor.Store.Load(1)
	if err != nil {
		t.Fatal(err)
	}
	second := sentAttempts(t, f, saved)
	if len(first) != 3 || len(second) != 3 {
		t.Fatalf("first=%+v second=%+v", first, second)
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("first=%+v second=%+v", first, second)
		}
	}
	runAttempt(t, f, saved, "exit 1")
	missing := saved.FixedTestRuns[3].Attempt
	d := Descriptor{Descriptor: jobspec.Descriptor{View: map[string]json.RawMessage{"fixedTestRuns": encode(first)}}}
	other, resumed := attemptFixture(t)
	resumed.Epoch = 4
	other.CurrentLeaseEpoch = 4
	other.Executor.carryReportedProgress(d, resumed, "", true, false)
	runAttempt(t, other, resumed, "exit 0")
	got := sentAttempts(t, other, resumed)
	if len(got) != 4 || got[3].Attempt == first[0].Attempt || got[3].Attempt == first[1].Attempt || got[3].Attempt == first[2].Attempt || got[3].Attempt == missing {
		t.Fatalf("runs=%+v", got)
	}
}

func TestFixedTestEnvironmentAttempt(t *testing.T) {
	for _, tc := range []struct {
		cmd, result string
		failures    int
	}{
		{`echo "EACCES: permission denied, lstat '/outside/cache'" >&2; exit 1`, "env_error", 0},
		{`echo 'no space left on device' >&2; exit 1`, "env_error", 0},
		{`missing_fixed_test_tool_914`, "env_error", 0},
		{"exit 126", "env_error", 0},
		{"exit 127", "env_error", 0},
		{"exit 1", "failed", 1},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			f, r := attemptFixture(t)
			runAttempt(t, f, r, tc.cmd)
			runs := sentAttempts(t, f, r)
			if len(runs) != 1 || runs[0].Result != tc.result || runs[0].Failures != tc.failures {
				t.Fatalf("runs=%+v", runs)
			}
		})
	}
}
func TestFixedTestImmediateHandoff(t *testing.T) {
	f, r := attemptFixture(t)
	d := Descriptor{Descriptor: jobspec.Descriptor{ID: 1}}
	_, err := f.Executor.publishFixedTest(context.Background(), d, Repository{TestCommand: []string{"/bin/sh", "-c", "exit 1"}, TestTimeoutSeconds: 10}, r)
	if err != nil {
		t.Fatal(err)
	}
	var view map[string]json.RawMessage
	if err := json.Unmarshal(f.ReceivedStates[len(f.ReceivedStates)-1].View, &view); err != nil {
		t.Fatal(err)
	}
	other, resumed := attemptFixture(t)
	d.View = view
	other.Executor.carryReportedProgress(d, resumed, "", true, false)
	_, err = other.Executor.publishFixedTest(context.Background(), d, Repository{TestCommand: []string{"/bin/sh", "-c", "exit 0"}, TestTimeoutSeconds: 10}, resumed)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Runs []journal.FixedTestRun `json:"fixedTestRuns"`
	}
	if err := json.Unmarshal(other.ReceivedStates[len(other.ReceivedStates)-1].View, &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent.Runs) != 2 || sent.Runs[0].Attempt == sent.Runs[1].Attempt || sent.Runs[0].Result != "failed" || sent.Runs[1].Result != "passed" {
		t.Fatalf("runs=%+v", sent.Runs)
	}
}
func TestFixedTestUnexecutedAndApplicationFailure(t *testing.T) {
	f, r := attemptFixture(t)
	marker := filepath.Join(r.Tree, "ran")
	_, err := f.Executor.fixedTest(context.Background(), Repository{FormatCommand: []string{"/bin/false"}, TestCommand: []string{"/bin/sh", "-c", "touch " + marker}, TestTimeoutSeconds: 10}, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("test command ran: %v", err)
	}
	if runs := sentAttempts(t, f, r); len(runs) != 0 {
		t.Fatalf("runs=%+v", runs)
	}
	runAttempt(t, f, r, `echo 'error: user: not found' >&2; exit 1`)
	runs := sentAttempts(t, f, r)
	if len(runs) != 1 || runs[0].Result != "failed" || runs[0].Failures != 1 {
		t.Fatalf("runs=%+v", runs)
	}
}
