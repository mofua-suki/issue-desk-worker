package execution

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"issue-desk-worker/internal/journal"
)

func TestFixedTestIntakeSerialization(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "workspaces"), 0700); err != nil {
		t.Fatal(err)
	}
	sandbox := filepath.Join(dir, "sandbox")
	if err := os.WriteFile(sandbox, []byte("#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "command")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch \"$1.started\"\nwhile [ ! -e \"$1.release\" ]; do sleep 0.05; done\nexit \"$2\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	e := &Executor{Config: Configuration{Fleet: Fleet{RuntimeDir: dir, Codex: sandbox, TestTimeoutSeconds: 10}}}
	type outcome struct {
		result TestResult
		err    error
	}
	start := func(ctx context.Context, name, repository, code string, timeout int) <-chan outcome {
		tree := filepath.Join(dir, name+"-tree")
		if err := os.Mkdir(tree, 0700); err != nil {
			t.Fatal(err)
		}
		ch := make(chan outcome, 1)
		go func() {
			result, err := e.fixedTest(ctx, Repository{TestCommand: []string{script, filepath.Join(dir, name), code}, TestTimeoutSeconds: timeout}, &journal.Record{Repo: repository, Tree: tree, Result: json.RawMessage(`{}`)})
			ch <- outcome{result, err}
		}()
		return ch
	}
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(dir, name+".started")); return err == nil }
	waitStart := func(name string) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for !exists(name) {
			select {
			case <-deadline:
				t.Fatalf("%s did not start", name)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	release := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name+".release"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	receive := func(ch <-chan outcome) outcome {
		t.Helper()
		select {
		case out := <-ch:
			return out
		case <-time.After(15 * time.Second):
			t.Fatal("fixed test did not finish")
			return outcome{}
		}
	}
	intake := "mofua-suki/issue-desk-intake"
	for _, code := range []string{"0", "1"} {
		first := "first" + code
		second := "second" + code
		a := start(context.Background(), first, intake, code, 10)
		waitStart(first)
		b := start(context.Background(), second, intake, "0", 1)
		// The second command's one-second deadline must start after the slot is acquired.
		time.Sleep(1200 * time.Millisecond)
		if exists(second) {
			t.Fatalf("%s started before %s finished", second, first)
		}
		release(first)
		got := receive(a)
		if got.err != nil || got.result.Passed != (code == "0") {
			t.Fatalf("first: %+v", got)
		}
		waitStart(second)
		release(second)
		if got := receive(b); got.err != nil || !got.result.Passed {
			t.Fatalf("second: %+v", got)
		}
	}
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	a := start(firstCtx, "interrupted", intake, "0", 10)
	waitStart("interrupted")
	ctx, cancel := context.WithCancel(context.Background())
	b := start(ctx, "cancelled", intake, "0", 10)
	time.Sleep(100 * time.Millisecond)
	cancel()
	if got := receive(b); !errors.Is(got.err, context.Canceled) || exists("cancelled") {
		t.Fatalf("cancelled waiter: %+v", got)
	}
	other := start(context.Background(), "other", "example/other", "0", 10)
	waitStart("other")
	release("other")
	if got := receive(other); got.err != nil || !got.result.Passed {
		t.Fatalf("other: %+v", got)
	}
	next := start(context.Background(), "after-interruption", intake, "0", 10)
	cancelFirst()
	if got := receive(a); got.err == nil && got.result.Passed {
		t.Fatalf("interrupted command passed: %+v", got)
	}
	waitStart("after-interruption")
	release("after-interruption")
	if got := receive(next); got.err != nil || !got.result.Passed {
		t.Fatalf("after interruption: %+v", got)
	}
}
