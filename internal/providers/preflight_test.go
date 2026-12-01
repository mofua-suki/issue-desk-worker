package providers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreflightRequiresReadableVersionAndSubscription(t *testing.T) {
	cli := filepath.Join(t.TempDir(), "codex")
	for _, tc := range []struct {
		version, auth string
		ok            bool
	}{{"codex-cli 0.160.1", "ChatGPT", true}, {"unreadable synthetic-secret", "ChatGPT", false}, {"codex-cli 0.160.1", "API key", false}} {
		script := "#!/bin/sh\nif [ \"$1\" = --version ]; then printf '%s\\n' '" + tc.version + "'; else printf '%s\\n' '" + tc.auth + "'; fi\n"
		if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		err := Preflight(context.Background(), cli, "")
		if (err == nil) != tc.ok {
			t.Fatalf("%+v: %v", tc, err)
		}
		if err != nil && strings.Contains(err.Error(), "synthetic-secret") {
			t.Fatal("CLI出力の秘密値を含めました")
		}
	}
}

// 事前確認の失敗は、どのCLIで何が足りないか（終了コード・表示の不足）を示し、CLIの出力は含めない。
func TestPreflightFailureNamesCLIAndReason(t *testing.T) {
	for i, tc := range []struct {
		script, want string
	}{
		{"if [ \"$1\" = --version ]; then echo 'synthetic-secret'; fi", "codexのCLIの版を確認できません（版の表示を読めません）"},
		{"if [ \"$1\" = --version ]; then echo 'synthetic-secret'; exit 4; fi", "codexのCLIの版を確認できません（終了コード 4）"},
		{"if [ \"$1\" = --version ]; then echo 'codex-cli 0.160.1'; else echo 'synthetic-secret'; exit 2; fi", "CodexのChatGPT認証を確認できません（終了コード 2）"},
		{"if [ \"$1\" = --version ]; then echo 'codex-cli 0.160.1'; else echo 'synthetic-secret'; fi", "CodexのChatGPT認証を確認できません（ChatGPTでのログインと表示されません）"},
	} {
		// 同じファイルを書き直して実行すると、並行する子プロセスの起動で text file busy になることがある。
		cli := filepath.Join(t.TempDir(), fmt.Sprintf("codex-%d", i))
		if err := os.WriteFile(cli, []byte("#!/bin/sh\n"+tc.script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		err := Preflight(context.Background(), cli, "")
		if err == nil || err.Error() != tc.want {
			t.Fatalf("%s: %v", tc.want, err)
		}
	}
}

func selectedCLIs(t *testing.T, claudeAuth string, agyStatus int) (string, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	makeCLI := func(name, version, auth string) string {
		path := filepath.Join(dir, name)
		script := fmt.Sprintf("#!/bin/sh\necho '%s ' \"$*\" >> '%s'\nif [ \"$1\" = --version ]; then echo '%s'; else %s; fi\n", name, log, version, auth)
		if err := os.WriteFile(path, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	codex := makeCLI("codex", "codex-cli 0.169.1", "echo ChatGPT")
	claude := makeCLI("claude", "2.1.289 (Claude Code)", "printf '%s\\n' '"+claudeAuth+"'")
	agy := makeCLI("agy", "1.2.9", fmt.Sprintf("[ \"$1\" = -p ] && [ \"$2\" = /usage ] || exit 99; exit %d", agyStatus))
	return codex, claude, agy, log
}

func TestSelectedProviderPreflight(t *testing.T) {
	const subscription = `{"loggedIn":true,"apiProvider":"firstParty","authMethod":"oauth"}`
	for _, tc := range []struct {
		name     string
		selected []string
		want     string
		fail     bool
	}{
		{"omitted", nil, "codex claude", false},
		{"claude", []string{"claude"}, "claude", false},
		{"antigravity", []string{"antigravity"}, "agy", false},
		{"multiple", []string{"codex", "claude", "antigravity"}, "codex claude agy", false},
		{"invalid", []string{"unknown"}, "", true},
		{"empty", []string{}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			codex, claude, agy, log := selectedCLIs(t, subscription, 0)
			rows, err := SelectedPreflightReport(context.Background(), codex, claude, agy, tc.selected)
			if (err != nil) != tc.fail {
				t.Fatalf("rows=%v err=%v", rows, err)
			}
			data, _ := os.ReadFile(log)
			for _, name := range []string{"codex", "claude", "agy"} {
				count := strings.Count(string(data), name+" ")
				if strings.Contains(tc.want, name) && count != 2 || !strings.Contains(tc.want, name) && count != 0 {
					t.Fatalf("calls: %s", data)
				}
			}
			if !tc.fail && len(rows) != len(strings.Fields(tc.want)) {
				t.Fatalf("rows: %v", rows)
			}
		})
	}
}

func TestSelectedProviderPreflightPreservesClaudeSubscription(t *testing.T) {
	for _, tc := range []struct {
		name, auth string
		ok         bool
	}{
		{"subscription", `{"loggedIn":true,"apiProvider":"firstParty","authMethod":"oauth"}`, true},
		{"api-key", `{"loggedIn":true,"apiProvider":"firstParty","authMethod":"api_key"}`, false},
		{"malformed", `{`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			codex, claude, agy, log := selectedCLIs(t, tc.auth, 0)
			_, err := SelectedPreflightReport(context.Background(), codex, claude, agy, []string{"claude"})
			if (err == nil) != tc.ok {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(log)
			if strings.Count(string(data), "claude ") != 2 || strings.Contains(string(data), "codex ") || strings.Contains(string(data), "agy ") {
				t.Fatalf("calls: %s", data)
			}
		})
	}
	t.Run("not selected", func(t *testing.T) {
		codex, claude, agy, log := selectedCLIs(t, `{`, 0)
		_, err := SelectedPreflightReport(context.Background(), codex, claude, agy, []string{"antigravity"})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(log)
		if strings.Contains(string(data), "claude ") {
			t.Fatalf("calls: %s", data)
		}
	})
}

func TestSelectedProviderPreflightFailures(t *testing.T) {
	const subscription = `{"loggedIn":true,"apiProvider":"firstParty","authMethod":"oauth"}`
	for _, tc := range []string{"missing", "bad-version", "auth"} {
		t.Run(tc, func(t *testing.T) {
			codex, claude, agy, _ := selectedCLIs(t, subscription, 3)
			if tc == "missing" {
				agy = filepath.Join(t.TempDir(), "missing")
			}
			if tc == "bad-version" {
				if err := os.WriteFile(agy, []byte("#!/bin/sh\necho invalid\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := SelectedPreflightReport(context.Background(), codex, claude, agy, []string{"antigravity"}); err == nil {
				t.Fatal("expected failure")
			}
		})
	}
}
