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
"run ./cmd/check-test-quality") exit "${TEST_QUALITY_STATUS:-0}";;
"run ./cmd/check-ai-usage-boundary") exit "${USAGE_CHECK_STATUS:-0}";;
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
	readCalls := func(t *testing.T) string {
		t.Helper()
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	const throughTestQuality = `env GOCACHE
env GOMODCACHE
gofmt -l ./main.go
run ./cmd/check-test-quality
`
	testCalls := func(t *testing.T) []string {
		t.Helper()
		var calls []string
		for _, line := range strings.Split(readCalls(t), "\n") {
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
	t.Run("test quality failure stops verification", func(t *testing.T) {
		_, err := run(t, []string{"TEST_QUALITY_STATUS=19"})
		if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 19 {
			t.Fatalf("verify.sh did not propagate the test quality check failure: %v", err)
		}
		if calls := readCalls(t); calls != throughTestQuality {
			t.Fatalf("Go and gofmt calls = %q, want %q", calls, throughTestQuality)
		}
	})
	t.Run("usage boundary failure stops verification", func(t *testing.T) {
		_, err := run(t, []string{"USAGE_CHECK_STATUS=17"})
		if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 17 {
			t.Fatalf("verify.sh did not propagate the usage check failure: %v", err)
		}
		if calls := testCalls(t); len(calls) != 0 {
			t.Fatalf("tests ran after the usage check failed: %q", calls)
		}
	})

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
		want := throughTestQuality + `run ./cmd/check-ai-usage-boundary
run golang.org/x/tools/cmd/deadcode@v0.52.0 -test ./...
run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
vet ./...
test -timeout=12m -race -run TestA ./...
`
		if calls := readCalls(t); calls != want {
			t.Fatalf("Go and gofmt calls = %q, want %q", calls, want)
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

// TestCheckDocs は一時ツリーの合成フィクスチャで scripts/check-docs.sh の上限検査と相対リンク検査を確認する。
func TestCheckDocs(t *testing.T) {
	run := func(t *testing.T, root string) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", filepath.Join(root, "scripts", "check-docs.sh"))
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_CEILING_DIRECTORIES="+filepath.Dir(root))
		cmd.WaitDelay = time.Second
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			t.Fatalf("check-docs.sh did not finish within 5 seconds: %s", out)
		}
		return string(out), err
	}
	writeFile := func(t *testing.T, root, rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("within limits and valid links", func(t *testing.T) {
		root := verifyRoot(t)
		writeFile(t, root, "AGENTS.md", "# Agents\n[readme](README.md#sec)\n[guide](docs/guide.md)\n")
		writeFile(t, root, "README.md", "# Readme\n[ext](https://example.com) [abs](/etc/hosts) [anchor](#top) [guide](docs/guide.md#part) [reference][guide] [titled][title]\n[guide]: docs/guide.md\n[title]: <docs/guide.md> \"Guide\"\n")
		writeFile(t, root, "docs/guide.md", "# Guide\n[back](../README.md)\n```\n[ignored](missing-in-code.md)\n```\n`[inline](missing-inline.md)`\n[text `[ignored](missing-nested.md)`](../README.md)\n")
		writeFile(t, root, ".tmp/draft.md", "[ignored](missing-in-tmp.md)\n")
		if out, err := run(t, root); err != nil {
			t.Fatalf("check-docs.sh failed for valid fixture: %v, output %q", err, out)
		}
	})

	t.Run("footnote is not a reference definition", func(t *testing.T) {
		root := verifyRoot(t)
		writeFile(t, root, "README.md", "本文[^1]\n[^1]: See guide\n")
		if out, err := run(t, root); err != nil {
			t.Fatalf("expected footnote to pass: %v, output %q", err, out)
		}
	})

	t.Run("AGENTS.md exceeds limit", func(t *testing.T) {
		root := verifyRoot(t)
		writeFile(t, root, "AGENTS.md", strings.Repeat("a", 5121))
		writeFile(t, root, "README.md", "# ok\n")
		out, err := run(t, root)
		if err == nil {
			t.Fatalf("expected non-zero exit for oversized AGENTS.md, output %q", out)
		}
		if !strings.Contains(out, "AGENTS.md") {
			t.Fatalf("expected AGENTS.md violation in output, got %q", out)
		}
	})

	t.Run("README.md exceeds limit", func(t *testing.T) {
		root := verifyRoot(t)
		writeFile(t, root, "AGENTS.md", "# ok\n")
		writeFile(t, root, "README.md", strings.Repeat("r", 14337))
		out, err := run(t, root)
		if err == nil {
			t.Fatalf("expected non-zero exit for oversized README.md, output %q", out)
		}
		if !strings.Contains(out, "README.md") {
			t.Fatalf("expected README.md violation in output, got %q", out)
		}
	})

	t.Run("total size exceeds limit", func(t *testing.T) {
		root := verifyRoot(t)
		writeFile(t, root, "AGENTS.md", strings.Repeat("a", 5120))
		writeFile(t, root, "README.md", strings.Repeat("r", 14337))
		out, err := run(t, root)
		if err == nil {
			t.Fatalf("expected non-zero exit for oversized total, output %q", out)
		}
		if !strings.Contains(out, "合計") {
			t.Fatalf("expected total size violation in output, got %q", out)
		}
	})

	t.Run("broken relative link", func(t *testing.T) {
		root := verifyRoot(t)
		writeFile(t, root, "AGENTS.md", "# ok\n")
		writeFile(t, root, "README.md", "# Readme\n[broken](docs/missing.md#sec)\n")
		out, err := run(t, root)
		if err == nil {
			t.Fatalf("expected non-zero exit for broken link, output %q", out)
		}
		if !strings.Contains(out, "docs/missing.md") {
			t.Fatalf("expected broken link path in output, got %q", out)
		}
	})

	for _, tc := range []struct {
		name, content, missing string
	}{
		{"reference link", "[案内][guide]\n[guide]: docs/missing.md\n", "docs/missing.md"},
		{"link in footnote", "本文[^1]\n[^1]: See [guide](missing.md)\n", "missing.md"},
		{"inline code reference label", "[`cmd`]\n[`cmd`]: missing.md\n", "missing.md"},
		{"inline code at start of line", "```inline```\n[x](missing.md)\n", "missing.md"},
		{"inline code and link on same line", "```inline``` [x](missing.md)\n", "missing.md"},
		{"first reference definition wins", "[x][a]\n[a]: missing.md\n[a]: ok.md\n", "missing.md"},
		{"reference destination on next line", "[x][a]\n[a]:\n  missing.md\n", "missing.md"},
		{"reference destination without indentation", "[x][a]\n[a]:\nmissing.md\n", "missing.md"},
		{"reference destination with brackets", "[x][a]\n[a]: docs/[id].md\n", "docs/[id].md"},
		{"reference title with escaped quotes", "[x][a]\n[a]: missing.md \"say \\\"hi\\\"\"\n", "missing.md"},
		{"pending definition before fence", "[a]:\n  ```\ncode\n  ```\n[x](missing.md)\n", "missing.md"},
		{"invalid definition is body", "[注意]: [x](missing.md) を参照\n", "missing.md"},
		{"different fence marker", "```\n~~~\n```\n[x](missing.md)\n", "missing.md"},
		{"shorter fence marker", "````\n```\n````\n[x](missing.md)\n", "missing.md"},
		{"nested image link", "[![badge](ok.png)](missing.md)\n", "missing.md"},
		{"nested image target", "[![badge](missing.png)](ok.png)\n", "missing.png"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := verifyRoot(t)
			writeFile(t, root, "README.md", tc.content)
			writeFile(t, root, "ok.png", "image")
			writeFile(t, root, "ok.md", "ok")
			out, err := run(t, root)
			if err == nil || !strings.Contains(out, tc.missing) {
				t.Fatalf("expected broken link %s and non-zero exit: %v, output %q", tc.missing, err, out)
			}
		})
	}

	t.Run("tracked non-ASCII filename", func(t *testing.T) {
		root := verifyRoot(t)
		writeFile(t, root, "docs/案内.md", "[x](missing.md)\n")
		for _, args := range [][]string{{"init", "-q"}, {"config", "--local", "core.quotePath", "true"}, {"add", "docs/案内.md"}} {
			cmd := exec.Command("git", args...)
			cmd.Dir = root
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v, output %q", args, err, out)
			}
		}
		config := exec.Command("git", "config", "--local", "--get", "core.quotePath")
		config.Dir = root
		if out, err := config.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "true" {
			t.Fatalf("local core.quotePath must be true: %v, output %q", err, out)
		}
		out, err := run(t, root)
		if err == nil || !strings.Contains(out, "missing.md") {
			t.Fatalf("expected tracked file broken link and non-zero exit: %v, output %q", err, out)
		}
	})

	t.Run("untracked fixture inside parent repository", func(t *testing.T) {
		parent := t.TempDir()
		cmd := exec.Command("git", "init", "-q", parent)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v, output %q", err, out)
		}
		tmp := filepath.Join(parent, "tmp")
		if err := os.Mkdir(tmp, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", tmp)
		root, err := os.MkdirTemp(tmp, "fixture-")
		if err != nil {
			t.Fatal(err)
		}
		setupVerifyRoot(t, root)
		writeFile(t, root, "README.md", "[broken](docs/missing.md)\n")
		out, err := run(t, root)
		if err == nil || !strings.Contains(out, "docs/missing.md") {
			t.Fatalf("expected untracked broken link and non-zero exit: %v, output %q", err, out)
		}
	})

}

// verifyRoot は、検証スクリプトだけを置いた一時のリポジトリ直下を作る。verify.sh は自分の場所の1つ上を直下とみなすので、
// 実際の作業ツリーを走査しない。
func verifyRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	setupVerifyRoot(t, root)
	return root
}

func setupVerifyRoot(t *testing.T, root string) {
	t.Helper()
	scripts, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"verify.sh", "check-go-quality.sh", "check-docs.sh"} {
		if err := os.Symlink(filepath.Join(scripts, name), filepath.Join(root, "scripts", name)); err != nil {
			t.Fatal(err)
		}
	}
}
