package apple

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"issue-desk-worker/internal/fleetconfig"
	"issue-desk-worker/internal/nativetest"
)

func TestNativeFailureDiagnostics(t *testing.T) {
	root := t.TempDir()
	tree := strings.Repeat("c", 40)
	git := filepath.Join(root, "git")
	sandbox := filepath.Join(root, "sandbox")
	for path, content := range map[string]string{
		git:     "#!/bin/sh\nfor arg do if [ \"$arg\" = write-tree ]; then echo " + tree + "; exit 0; fi; done\nexit 0\n",
		sandbox: "#!/bin/sh\nshift 3\nexec \"$@\"\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	worker, server := "worker-secret-example", "server-secret-example"
	workerFile, serverFile := filepath.Join(root, "worker"), filepath.Join(root, "server")
	for path, content := range map[string]string{workerFile: worker, serverFile: server} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a := &Runner{Root: root, sandbox: sandbox, Config: fleetconfig.Configuration{Fleet: fleetconfig.Fleet{Git: git, GiteaURL: "https://git.invalid", WorkerTokenFile: workerFile}}}
	a.Bootstrap.ServerTokenFile = serverFile
	target := nativetest.Target{Host: "apple", Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), Tree: tree}
	known := "sk-" + strings.Repeat("x", 30)
	cases := []struct {
		name, stdout, stderr string
		expected             []string
	}{
		{"xcode", "Test Case '-[RunnerTests testAlarm]' failed\nerror: some build error\npreceding marker\n** TEST FAILED **\n", "", []string{"testAlarm", "error: some build error", "preceding marker"}},
		{"flutter and listing", "before flutter\n[E] flutter failure\nafter flutter\nSome tests failed\nFailing tests:\n  RunnerTests/testOther\n\nlast line\n", "", []string{"before flutter", "[E] flutter failure", "after flutter", "Some tests failed", "RunnerTests/testOther", "last line"}},
		{"secrets", "out " + worker + " " + server + " " + known + "\n", "err " + worker + " " + server + " " + known + "\n", []string{"out [秘密] [秘密] [REDACTED]", "err [秘密] [秘密] [REDACTED]"}},
		{"both tails", strings.Repeat("o", 5000) + "\nstdout tail\n", strings.Repeat("e", 5000) + "\nstderr tail\n", []string{"stdout tail", "stderr tail"}},
		{"long priority with short tail", "Test Case '-[RunnerTests testLongFailure]' failed " + strings.Repeat("😀", 775) + "\nordinary tail\n", "", []string{"testLongFailure", "ordinary tail"}},
		{"long output", strings.Repeat("😀", 200000) + "\nlast line survives\n", "", []string{"last line survives"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr := filepath.Join(root, "stdout"), filepath.Join(root, "stderr")
			if err := os.WriteFile(stdout, []byte(tc.stdout), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(stderr, []byte(tc.stderr), 0600); err != nil {
				t.Fatal(err)
			}
			command := []string{"/bin/sh", "-c", "cat " + shellArg(stdout) + "; cat " + shellArg(stderr) + " >&2; exit 65"}
			result := a.execute(context.Background(), "owner/project", target, fleetconfig.Repository{TestCommand: command})
			if result.Status != "failed" || !strings.Contains(result.Message, "終了コード 65") {
				t.Fatalf("unexpected result: %+v", result)
			}
			for _, want := range tc.expected {
				if !strings.Contains(result.Message, want) {
					t.Errorf("missing %q in %q", want, result.Message)
				}
			}
			for _, secret := range []string{worker, server, known} {
				if strings.Contains(result.Message, secret) {
					t.Error("secret exposed")
				}
			}
			if len([]rune(result.Message)) > 16000 || len(utf16.Encode([]rune(result.Message))) > 3000 {
				t.Fatal("message exceeds limit")
			}
		})
	}
}
