package execution

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"issue-desk-worker/internal/journal"
)

// 受付のブラウザ試験の道具（Caddy・Chromium）と Chromium の起動検査は、固定テスト本体の段だけで使う。
// 整形の段（formatCommand）でも起動検査をしていたので、固定テスト1回につき検査が2回走っていた。
func TestBrowserProbeRunsOnlyForFixedTestCommand(t *testing.T) {
	dir := t.TempDir()
	caddy, chromium, codex, log := filepath.Join(dir, "caddy"), filepath.Join(dir, "chromium"), filepath.Join(dir, "codex"), filepath.Join(dir, "calls.log")
	for _, path := range []string{caddy, chromium} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\ncase $* in *--dump-dom*) echo probe >> '" + log + "'; exit 0;; esac\n" +
		"case $* in *format-step*) step=format;; *) step=test;; esac\n" +
		"printf '%s %s %s\\n' \"$step\" \"${ISSUE_DESK_TEST_CADDY-unset}\" \"${ISSUE_DESK_TEST_CHROMIUM-unset}\" >> '" + log + "'\nexit 0\n"
	if err := os.WriteFile(codex, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "workspaces"), 0700); err != nil {
		t.Fatal(err)
	}
	e := &Executor{Config: Configuration{Fleet: Fleet{RuntimeDir: dir, Codex: codex}}}
	e.browserTools = func() (string, string) { return caddy, chromium }
	repo := Repository{FormatCommand: []string{"/bin/echo", "format-step"}, TestCommand: []string{"/bin/true"}, TestTimeoutSeconds: 10}
	result, err := e.fixedTest(context.Background(), repo, &journal.Record{Repo: "mofua-suki/issue-desk-intake", Tree: dir, Result: json.RawMessage(`{}`)})
	if err != nil || !result.Passed {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	want := "format unset unset\nprobe\ntest " + caddy + " " + chromium + "\n"
	if got := string(data); got != want {
		t.Fatalf("calls:\n%s\nwant:\n%s", got, want)
	}
	if strings.Count(string(data), "probe") != 1 {
		t.Fatalf("probe count: %s", data)
	}
}
