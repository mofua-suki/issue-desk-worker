package execution

import (
	"bytes"
	"encoding/json"
	"errors"
	"issue-desk-worker/internal/gitwork"
	"issue-desk-worker/internal/intake"
	"issue-desk-worker/internal/process"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMirrorTransportFailureWithUnrelatedBrokenObject(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(map[bool]string{false: "open", true: "retry"}[retry], func(t *testing.T) {
			f := newPipeline(t, "approve")
			w := continuationWorkspace(t, f)
			// Use the product's Git environment, isolated from the runner's configuration.
			isolated := process.CleanEnv(map[string]string{"GIT_TERMINAL_PROMPT": "0", "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null"})
			missing := "1111111111111111111111111111111111111111"
			cmd := exec.Command("git", "--git-dir", w.Mirror, "mktree", "--missing")
			cmd.Env = isolated
			cmd.Stdin = strings.NewReader("100644 blob " + missing + "\tmissing\n")
			tree, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			f.git(f.root, "--git-dir", w.Mirror, "update-ref", "refs/tags/unrelated", strings.TrimSpace(string(tree)))
			check := exec.Command("git", "--git-dir", w.Mirror, "fsck", "--full")
			check.Env = isolated
			out, err := check.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || !strings.Contains(string(out), missing) {
				t.Fatalf("expected fsck to report the unrelated missing object: %v %s", err, out)
			}
			if retry {
				var d Descriptor
				if err := json.Unmarshal(f.Job.Raw, &d); err != nil {
					t.Fatal(err)
				}
				d.View["retryFromBase"] = encode(map[string]int{"generation": d.Generation})
				f.Job.Raw = encode(d)
			}
			// Only the inspection fetch fails, with a known transport message, so the
			// corrupt-mirror path is reached and must not classify it as corruption.
			wrapper := filepath.Join(f.root, "transport-git")
			marker := wrapper + ".reached"
			// The marker path stays out of the script so that any temporary path is safe.
			// Match whole arguments: the fetch subcommand and the inspection refspec.
			writeFixtureGit(t, wrapper, "#!/bin/sh\nfetch=\ninspect=\nfor arg do\n case \"$arg\" in\n fetch) fetch=1;;\n '+refs/*:refs/remotes/inspection/*') inspect=1;;\n esac\ndone\nif [ -n \"$fetch\" ] && [ -n \"$inspect\" ]; then : > \"$0.reached\"; echo 'unpack failed: connection reset secret-token' >&2; exit 128; fi\nexec /usr/bin/git \"$@\"\n")
			f.Executor.Config.Git = wrapper
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(old)
			api := &diagnosticRunnerAPI{assignment: intake.Assignment{Job: &f.Job, Lease: &intake.Lease{Epoch: f.Job.LeaseEpoch, ExpiresAt: time.Now().Add(10 * time.Minute)}}, states: make(chan intake.State, 1)}
			state, err := awaitMirrorDiagnostic(t, api, diagnosticRunnerExecutor{executor: f.Executor, errors: make(chan error, 1)})
			log.SetOutput(old)
			if _, statErr := os.Stat(marker); statErr != nil {
				t.Fatalf("inspection fetch was not reached: %v err=%v", statErr, err)
			}
			var diagnostic *ExecutionError
			var view struct {
				Error map[string]string `json:"lastExecutionError"`
			}
			payload, marshalErr := json.Marshal(state)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			sent := logs.String() + string(payload)
			if err == nil || gitwork.IsMirrorTerminal(err) || !errors.As(err, &diagnostic) || diagnostic.SafeExecutionReason() == gitwork.ErrMirrorCorrupt.Error() || strings.Contains(diagnostic.SafeExecutionReason()+sent, "secret-token") || strings.Contains(sent, "unpack failed") {
				t.Fatalf("transport misclassified: state=%+v err=%v log=%s", state, err, logs.String())
			}
			if json.Unmarshal(state.View, &view) != nil || view.Error == nil || view.Error["kind"] != "execution_error" || !validRFC3339(view.Error["at"]) || view.Error["reason"] == gitwork.ErrMirrorCorrupt.Error() || state.Status != "running" || state.HoldReason != "" || len(state.Result) != 0 {
				t.Fatalf("transport misclassified: state=%+v err=%v log=%s", state, err, logs.String())
			}
		})
	}
}
