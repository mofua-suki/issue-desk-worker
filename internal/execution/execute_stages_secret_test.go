package execution

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"issue-desk-worker/internal/gitwork"
	"issue-desk-worker/internal/journal"
	"issue-desk-worker/internal/providers"
)

func secretResumeFixture(t *testing.T, stage, name, value string) (*pipelineFixture, *gitwork.Workspace, string) {
	t.Helper()
	f := newPipeline(t, "approve")
	ctx := context.Background()
	c := gitwork.Config{Git: f.Executor.Config.Git, Root: f.Executor.Config.RuntimeDir, BaseURL: f.Executor.Config.GiteaURL, TokenFile: f.Executor.Config.WorkerTokenFile, Executable: f.Executor.Executable, User: f.Executor.Config.GitUser}
	w, err := gitwork.Open(ctx, c, "owner/project", "main", f.Branch, 1)
	if err != nil {
		t.Fatal(err)
	}
	head, err := w.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base, err := w.Base(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Tree, name), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
	r := &journal.Record{ID: 1, Repo: "owner/project", Issue: 7, Stage: stage, Branch: f.Branch, Provider: "codex", Head: head, Base: base}
	if err := f.Executor.Store.Save(r); err != nil {
		t.Fatal(err)
	}
	return f, w, head
}

func TestResumedSecretPendingGoesToImplementation(t *testing.T) {
	for _, stage := range []string{"implement", "implement_report"} {
		t.Run(stage, func(t *testing.T) {
			token := "gh" + "p_" + strings.Repeat("A", 24)
			f, w, head := secretResumeFixture(t, stage, "pending.txt", token)
			call := f.Executor.Call
			called := false
			f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
				if !req.Review {
					called = true
					if !strings.Contains(req.Prompt, "pending.txt") || !strings.Contains(req.Prompt, "literal") || strings.Contains(req.Prompt, token) {
						t.Error("unsafe or incomplete implementation instruction")
					}
					if got := f.git(w.Tree, "rev-parse", "HEAD"); got != head {
						t.Error("pending change was committed before implementation")
					}
					if err := os.WriteFile(filepath.Join(w.Tree, "pending.txt"), []byte("corrected\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return call(ctx, req)
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil || state.Status == "failed" || !called {
				t.Fatalf("state=%+v err=%v called=%v", state, err, called)
			}
		})
	}
}

func TestSecretPendingStillStopsAfterImplementation(t *testing.T) {
	for _, stage := range []string{"implement", "test", "test_report", "review"} {
		t.Run(stage, func(t *testing.T) {
			token := "gh" + "p_" + strings.Repeat("B", 24)
			f, w, head := secretResumeFixture(t, stage, "pending.txt", token)
			called := false
			call := f.Executor.Call
			f.Executor.Call = func(ctx context.Context, req providers.Request) (providers.Answer, error) {
				called = true
				return call(ctx, req)
			}
			state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
			if err != nil || state.Status != "failed" || (stage == "implement") != called {
				t.Fatalf("state=%+v err=%v called=%v", state, err, called)
			}
			if got := f.git(w.Tree, "rev-parse", "HEAD"); got != head {
				t.Fatal("secret was committed")
			}
		})
	}
}
