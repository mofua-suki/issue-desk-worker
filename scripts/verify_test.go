package scripts

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// VERIFY_TEST_FLAGS（make check の -race）は、internal/execution の組分けを保ったまま各 go test に付く。
// 引数で渡すと組に分けずに1プロセスで流すので、-race 付きでは期限12分を超えていた。
func TestVerifyTestFlagsKeepExecutionShards(t *testing.T) {
	dir := t.TempDir()
	root := verifyRoot(t)
	// gofmt が1回呼ばれるように .go を1つ置く。
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "go.log")
	fake := filepath.Join(dir, "go")
	script := `#!/bin/sh
printf '%s\n' "$*" >> '` + log + `'
case "$1 $2" in
"env GOCACHE"|"env GOMODCACHE") echo '` + dir + `/cache';;
"list ./...")
  [ -z "${EMPTY_PACKAGE_LIST:-}" ] || exit 0
  printf '%s\n' issue-desk-worker/internal/execution issue-desk-worker/internal/other
  exit "${PACKAGE_LIST_STATUS:-0}";;
esac
case "$*" in
*-list*)
  printf '%s\n' TestA TestB TestC ok
  exit "${TEST_LIST_STATUS:-0}";;
*"-run ^(TestB)\$"*) [ -n "${FAIL_SHARD:-}" ] && exit 1;;
esac
case "$*" in
*-run*) printf '%s\n' "$*";;
esac
exit 0
`
	if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	gofmt := filepath.Join(dir, "gofmt")
	if err := os.WriteFile(gofmt, []byte("#!/bin/sh\nprintf 'gofmt %s\\n' \"$*\" >> '"+log+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, extra []string, args ...string) (string, error) {
		t.Helper()
		if err := os.Remove(log); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", append([]string{filepath.Join(root, "scripts", "verify.sh")}, args...)...)
		cmd.WaitDelay = time.Second
		cmd.Env = append(os.Environ(), "GO="+fake, "GOFMT="+gofmt, "VERIFY_TEST_FLAGS=-race", "VERIFY_EXECUTION_SHARDS=3", "TMPDIR="+dir)
		cmd.Env = append(cmd.Env, extra...)
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			t.Fatalf("verify.sh did not finish within 5 seconds: %s", out)
		}
		if err != nil {
			t.Logf("verify.sh: %s", out)
		}
		return string(out), err
	}
	testCalls := func(t *testing.T) []string {
		t.Helper()
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		var calls []string
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "test ") && !strings.Contains(line, "-list") {
				calls = append(calls, line)
			}
		}
		return calls
	}
	if _, err := run(t, nil); err != nil {
		t.Fatal(err)
	}
	tests := testCalls(t)
	if len(tests) != 4 {
		t.Fatalf("go test calls: %q", tests)
	}
	for _, shard := range []string{"TestA", "TestB", "TestC"} {
		found := false
		for _, line := range tests {
			found = found || strings.Contains(line, "-race -run ^("+shard+")$ ./internal/execution")
		}
		if !found {
			t.Fatalf("shard %s missing -race: %q", shard, tests)
		}
	}
	if !strings.Contains(strings.Join(tests, "\n"), "-race issue-desk-worker/internal/other") {
		t.Fatalf("other packages missing -race: %q", tests)
	}
	if _, err := run(t, []string{"FAIL_SHARD=1"}); err == nil {
		t.Fatal("a failing shard must fail verify.sh")
	}
	for _, tc := range []struct {
		name string
		env  string
		code int
	}{
		{"test listing fails after output", "TEST_LIST_STATUS=7", 7},
		{"package listing fails after output", "PACKAGE_LIST_STATUS=9", 9},
		{"package listing is empty", "EMPTY_PACKAGE_LIST=1", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := run(t, []string{tc.env})
			if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != tc.code {
				t.Errorf("verify.sh returned %v, want exit status %d", err, tc.code)
			}
			if calls := testCalls(t); len(calls) != 0 {
				t.Errorf("unexpected go test calls: %q", calls)
			}
		})
	}
	for _, tc := range []struct {
		value string
		order []string
	}{
		{"+3", []string{"TestC", "TestA", "TestB"}},
		{" 3 ", []string{"TestC", "TestA", "TestB"}},
		{"", []string{"TestA", "TestB", "TestC"}},
		{"08", []string{"TestA", "TestB", "TestC"}},
		{"2147483647", []string{"TestA", "TestB", "TestC"}},
	} {
		t.Run("shards="+tc.value, func(t *testing.T) {
			out, err := run(t, []string{"VERIFY_EXECUTION_SHARDS=" + tc.value})
			if err != nil {
				t.Fatal(err)
			}
			var want strings.Builder
			for _, name := range tc.order {
				want.WriteString("test -timeout=12m -race -run ^(" + name + ")$ ./internal/execution\n")
			}
			if out != want.String() {
				t.Fatalf("execution shard output = %q, want %q", out, want.String())
			}
		})
	}
	for _, value := range []string{"0", "000", "-1", "abc", "1.5", "999999999999999999999999999999"} {
		t.Run("invalid shards="+value, func(t *testing.T) {
			out, err := run(t, []string{"VERIFY_EXECUTION_SHARDS=" + value})
			if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 1 || !strings.Contains(out, "VERIFY_EXECUTION_SHARDS") {
				t.Fatalf("verify.sh did not reject the invalid shard count: %v, output %q", err, out)
			}
			if data, err := os.ReadFile(log); !os.IsNotExist(err) {
				t.Fatalf("expected no Go or gofmt calls, got log %q and read error %v", data, err)
			}
		})
	}
	t.Run("arguments ignore invalid shards", func(t *testing.T) {
		if _, err := run(t, []string{"VERIFY_EXECUTION_SHARDS=abc"}, "-run", "TestA"); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		want := `env GOCACHE
env GOMODCACHE
gofmt -l ./main.go
run golang.org/x/tools/cmd/deadcode@v0.52.0 -test ./...
run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
vet ./...
test -timeout=12m -race -run TestA ./...
`
		if string(data) != want {
			t.Fatalf("Go and gofmt calls = %q, want %q", data, want)
		}
	})
}

// 作業ツリーの .tmp/ に置いた整形前の .go 断片では固定検証が落ちず、ほかの場所の整形前のファイルでは落ちる。
func TestVerifyGofmtSkipsWorkTreeTmp(t *testing.T) {
	// 固定検証と同じく GOFMT があればそれを、無ければ PATH の gofmt を使う。
	gofmt := os.Getenv("GOFMT")
	if gofmt == "" {
		gofmt = "gofmt"
	}
	gofmt, err := exec.LookPath(gofmt)
	if err != nil {
		t.Fatalf("gofmt が見つかりません（verify.sh も同じ gofmt を使います）: %v", err)
	}
	root := verifyRoot(t)
	for _, dir := range []string{".tmp", "internal"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	fake := filepath.Join(root, "fake-go")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\ncase \"$1\" in env) echo '"+root+"/cache';; esac\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	unformatted := []byte("package x\nfunc  F( ) {}\n")
	if err := os.WriteFile(filepath.Join(root, ".tmp", "fragment.go"), unformatted, 0600); err != nil {
		t.Fatal(err)
	}
	run := func() (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", filepath.Join(root, "scripts", "verify.sh"), "-run", "TestNone")
		cmd.WaitDelay = time.Second
		cmd.Env = append(os.Environ(), "GO="+fake, "GOFMT="+gofmt, "TMPDIR="+root)
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			t.Fatalf("verify.sh did not finish within 30 seconds: %s", out)
		}
		return string(out), err
	}
	if out, err := run(); err != nil {
		t.Fatalf("an unformatted file under .tmp/ failed verify.sh: %v, output %q", err, out)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "bad.go"), unformatted, 0600); err != nil {
		t.Fatal(err)
	}
	out, err := run()
	if err == nil || !strings.Contains(out, "internal/bad.go") || strings.Contains(out, "fragment.go") {
		t.Fatalf("verify.sh must report only the unformatted file outside .tmp/: %v, output %q", err, out)
	}
}

// verifyRoot は、検証スクリプトだけを置いた一時のリポジトリ直下を作る。verify.sh は自分の場所の1つ上を直下とみなすので、
// 実際の作業ツリーを走査しない。
func verifyRoot(t *testing.T) string {
	t.Helper()
	scripts, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"verify.sh", "check-go-quality.sh"} {
		if err := os.Symlink(filepath.Join(scripts, name), filepath.Join(root, "scripts", name)); err != nil {
			t.Fatal(err)
		}
	}
	return root
}
