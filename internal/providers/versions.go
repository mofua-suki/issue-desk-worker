package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"issue-desk-worker/internal/cause"
	"issue-desk-worker/internal/process"
	"os"
	"time"
)

func versionReports(ctx context.Context, codex, claude string, expected map[string]string) ([]map[string]any, error) {
	return selectedVersionReports(ctx, []providerCLI{{"codex", codex}, {"claude", claude}}, expected)
}

type providerCLI struct{ name, path string }

func selectedVersionReports(ctx context.Context, clis []providerCLI, expected map[string]string) ([]map[string]any, error) {
	var reports []map[string]any
	for _, cli := range clis {
		if cli.path == "" {
			continue
		}
		out, err := process.Run(ctx, cli.path, []string{"--version"}, process.Options{Timeout: 20 * time.Second})
		current := parseCLIVersion(cli.name, out.Out+"\n"+out.Err)
		if err != nil || out.Code != 0 || current == "" || len(current) > 100 {
			return nil, checkFailure(cli.name+"のCLIの版を確認できません", err, out.Code, "版の表示を読めません")
		}
		want := expected[cli.name]
		reason := ""
		if want == "" {
			want = "不明"
			reason = "イメージの版定義を読めません"
		} else if want != current {
			reason = "CLIの版がイメージの定義と違います"
		}
		row := map[string]any{"cli": cli.name, "current": current, "expected": want, "at": time.Now().UnixMilli()}
		if reason != "" {
			row["reason"] = reason
		}
		reports = append(reports, row)
	}
	return reports, nil
}

// SelectedPreflightReport checks only the explicitly selected providers. A nil
// selection preserves the existing preflight behavior.
func SelectedPreflightReport(ctx context.Context, codex, claude, antigravity string, selected []string) ([]map[string]any, error) {
	if selected == nil {
		return PreflightReport(ctx, codex, claude)
	}
	paths := map[string]string{"codex": codex, "claude": claude, "antigravity": antigravity}
	chosen := map[string]bool{}
	for _, name := range selected {
		path, ok := paths[name]
		if !ok || chosen[name] || path == "" {
			return nil, fmt.Errorf("AI実行先の選択が不正です: %s", name)
		}
		chosen[name] = true
	}
	if len(chosen) == 0 {
		return nil, fmt.Errorf("AI実行先が選択されていません")
	}
	var clis []providerCLI
	for _, name := range []string{"codex", "claude", "antigravity"} {
		if chosen[name] {
			clis = append(clis, providerCLI{name, paths[name]})
		}
	}
	expected := map[string]string{}
	if raw, err := os.ReadFile("/app/deploy/versions.json"); err == nil {
		_ = json.Unmarshal(raw, &expected)
	}
	reports, err := selectedVersionReports(ctx, clis, expected)
	if err != nil {
		return nil, err
	}
	if chosen["codex"] {
		claudePath := ""
		if chosen["claude"] {
			claudePath = claude
		}
		if err = preflightAuth(ctx, codex, claudePath); err != nil {
			return nil, err
		}
	} else if chosen["claude"] {
		if err = preflightClaudeAuth(ctx, claude); err != nil {
			return nil, err
		}
	}
	if chosen["antigravity"] {
		result, runErr := process.Run(ctx, antigravity, []string{"-p", "/usage"}, process.Options{Timeout: 20 * time.Second})
		if runErr != nil || result.Code != 0 {
			return nil, checkFailure("Antigravityの認証を確認できません", runErr, result.Code, "認証を確認できません")
		}
	}
	return reports, nil
}

func preflightClaudeAuth(ctx context.Context, claude string) error {
	result, err := process.Run(ctx, claude, []string{"auth", "status", "--json"}, process.Options{Timeout: 20 * time.Second})
	if err != nil || result.Code != 0 || !claudeSubscription(result.Out) {
		return checkFailure("Claudeの契約アカウントの認証を確認できません", err, result.Code, "契約アカウントでのログインと表示されません")
	}
	return nil
}

// checkFailure names why a CLI check failed without the CLI's output, which
// may carry account details: the kind of a start failure, the exit code, or
// unreadable for an output that did not say what was expected.
func checkFailure(message string, err error, code int, unreadable string) error {
	switch {
	case err != nil:
		return cause.New(message, err)
	case code != 0:
		return fmt.Errorf("%s（終了コード %d）", message, code)
	}
	return fmt.Errorf("%s（%s）", message, unreadable)
}

func PreflightReport(ctx context.Context, codex, claude string) ([]map[string]any, error) {
	expected := map[string]string{}
	if raw, err := os.ReadFile("/app/deploy/versions.json"); err == nil {
		_ = json.Unmarshal(raw, &expected)
	}
	reports, err := versionReports(ctx, codex, claude, expected)
	if err != nil {
		return nil, err
	}
	if err = preflightAuth(ctx, codex, claude); err != nil {
		return nil, err
	}
	return reports, nil
}
func Preflight(ctx context.Context, codex, claude string) error {
	_, err := PreflightReport(ctx, codex, claude)
	return err
}
