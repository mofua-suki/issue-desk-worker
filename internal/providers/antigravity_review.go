package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"issue-desk-worker/internal/process"
)

const (
	agyReviewCLI     = "/opt/agent-tools/lib/antigravity/antigravity"
	agyReviewVersion = "1.5.13"
	agyTokenName     = "antigravity-oauth-token"
	agyReviewBwrap   = "/opt/agent-tools/lib/antigravity/bwrap"
	agyReviewHome    = "/home/node"
	agyReviewProfile = agyReviewHome + "/.gemini/antigravity-cli"
	agyReviewProject = "/workspace"

	agyReviewConfig    = agyReviewHome + "/.gemini/config"
	agyReviewAgent     = "issue-desk-read-only-review"
	agyReviewAgentFile = agyReviewConfig + "/agents/" + agyReviewAgent + ".md"
)

const agyReviewAgentDefinition = `---
name: issue-desk-read-only-review
description: Review the supplied diff without external tools.
tools: []
mainAgent: true
subagent: false
commandExecutionPolicy: "off"
---
Review the supplied text and diff. Return a single JSON object conforming to the schema below.
Include every required field. Do not put commentary or Markdown fences around the JSON.
If the input does not establish a fact, record the uncertainty in the review.

Review JSON Schema:

`

var errAgyReviewIsolation = errors.New("Antigravity独立レビューのプロセス隔離を確立できません")

func callAntigravityReview(ctx context.Context, r Request) (Answer, error) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return Answer{}, fmt.Errorf("%w（Linux x86_64 が必要です）", errAgyReviewIsolation)
	}
	if _, err := exec.LookPath(agyReviewBwrap); err != nil {
		return Answer{}, fmt.Errorf("%w（配備用イメージの bubblewrap が必要です）", errAgyReviewIsolation)
	}
	bin, err := exec.LookPath(r.Antigravity)
	if err != nil {
		return Answer{}, errors.New("Antigravity独立レビュー用CLIがありません")
	}
	bin, err = filepath.EvalSymlinks(bin)
	if err != nil || (bin != "/opt/agent-tools/bin/agy" && bin != agyReviewCLI) {
		return Answer{}, errors.New("Antigravity独立レビューには配備済みの公式CLIが必要です")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return Answer{}, errors.New("Antigravity独立レビューのホームを解決できません")
	}
	profilePath := filepath.Join(home, ".gemini", "antigravity-cli")
	profileInfo, err := os.Lstat(profilePath)
	if err != nil || !profileInfo.IsDir() {
		return Answer{}, errors.New("Antigravity独立レビューには既存プロファイルのディレクトリが必要です")
	}
	profile, err := filepath.EvalSymlinks(profilePath)
	if err != nil {
		return Answer{}, errors.New("Antigravity独立レビューの既存プロファイルを解決できません")
	}
	settings := filepath.Join(profile, "settings.json")
	configured, err := filepath.EvalSymlinks(r.AntigravitySettings)
	info, statErr := os.Lstat(settings)
	if err != nil || configured != settings || statErr != nil || !agyReviewRegularFile(info) {
		return Answer{}, errors.New("独立レビューの設定には既存の Antigravity プロファイル内の settings.json が必要です")
	}
	r.AntigravitySettings = settings
	return runAntigravityReview(ctx, r, agyReviewSandbox{Launcher: agyReviewBwrap, Binary: agyReviewCLI}, profile)
}

type agyReviewSandbox struct {
	Launcher, Binary string
	ProfileArgs      []string
}

func runAntigravityReview(ctx context.Context, r Request, box agyReviewSandbox, profile string) (Answer, error) {
	rules, err := antigravityConfig(r)
	if err != nil {
		return Answer{}, err
	}
	prompt, err := agyReviewPrompt(r)
	if err != nil {
		return Answer{}, err
	}
	if !filepath.IsAbs(r.Policy.Temp) {
		return Answer{}, errAgyReviewIsolation
	}
	scratch, err := os.MkdirTemp(r.Policy.Temp, "agy-review-")
	if err != nil {
		return Answer{}, errAgyReviewIsolation
	}
	defer os.RemoveAll(scratch)
	// Verify the launcher and CLI before copying authentication state.
	result, runErr := box.run(ctx, []string{"--version"}, "", 10*time.Second, nil)
	if runErr != nil {
		return Answer{}, fmt.Errorf("%w（bubblewrap 内での CLI 起動確認: %w）", errAgyReviewIsolation, runErr)
	}
	if result.Code != 0 {
		return Answer{}, fmt.Errorf("%w（bubblewrap 内での CLI 起動確認: %s。ユーザー名前空間とマウントの許可を確認してください）", errAgyReviewIsolation, result.Termination)
	}
	if strings.TrimSpace(result.Out) != agyReviewVersion {
		return Answer{}, fmt.Errorf("Antigravity独立レビューにはCLI %s が必要です", agyReviewVersion)
	}
	reviewProfile := filepath.Join(scratch, "profile")
	if err := os.Mkdir(reviewProfile, 0700); err != nil {
		return Answer{}, errAgyReviewIsolation
	}
	if err := copyAgyReviewToken(profile, reviewProfile); err != nil {
		return Answer{}, err
	}

	rules = append(rules, "read_file(*)", "write_file(*)", "command(*)", "unsandboxed(*)", "mcp(*)", "read_url(*)", "execute_url(*)")
	raw, err := json.Marshal(map[string]any{
		"allowNonWorkspaceAccess": false, "enableTerminalSandbox": true, "useG1Credits": false,
		"toolPermission": "strict", "trustedWorkspaces": []string{agyReviewProject},
		"permissions": map[string]any{"deny": rules},
	})
	settings := filepath.Join(reviewProfile, "settings.json")
	if err != nil || os.WriteFile(settings, raw, 0600) != nil {
		return Answer{}, errAgyReviewIsolation
	}

	agent := filepath.Join(scratch, agyReviewAgent+".md")
	agentDefinition := append([]byte(agyReviewAgentDefinition), Schema(true)...)
	if err := os.WriteFile(agent, agentDefinition, 0600); err != nil {
		return Answer{}, errAgyReviewIsolation
	}
	// OAuth refresh and CLI state changes stay in this invocation's profile.
	box.ProfileArgs = []string{"--bind", reviewProfile, agyReviewProfile,
		"--ro-bind", settings, agyReviewProfile + "/settings.json",
		"--dir", filepath.Dir(agyReviewAgentFile), "--ro-bind", agent, agyReviewAgentFile}

	request, err := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"content": prompt}})
	if err != nil {
		return Answer{}, errAgyReviewIsolation
	}
	args := []string{"--input-format", "stream-json", "--output-format", "stream-json",
		"--model", r.Settings.Model, "--agent", agyReviewAgent, "--new-project", "--disable-slash-commands", "--json-schema", string(Schema(true))}
	reviewCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	result, runErr = box.run(reviewCtx, args, string(request)+"\n", r.Timeout, func(line string) {
		if parseAgyReviewEvent(line).forbidden() {
			cancel()
		}
	})
	return agyReviewAnswer(r, result, runErr)
}

func copyAgyReviewToken(profile, destination string) error {
	const maxTokenBytes = 1 << 20
	unavailable := errors.New("Antigravity独立レビューのファイル認証を利用できません")
	root, err := os.OpenRoot(profile)
	if err != nil {
		return unavailable
	}
	defer root.Close()
	info, err := root.Lstat(agyTokenName)
	if err != nil || !agyReviewRegularFile(info) || info.Size() <= 0 || info.Size() > maxTokenBytes {
		return unavailable
	}
	file, err := openAgyReviewToken(root)
	if err != nil {
		return unavailable
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !agyReviewRegularFile(opened) || !os.SameFile(info, opened) {
		return unavailable
	}
	token, err := io.ReadAll(io.LimitReader(file, maxTokenBytes+1))
	if err != nil || len(token) == 0 || len(token) > maxTokenBytes || int64(len(token)) != opened.Size() {
		return unavailable
	}
	after, err := file.Stat()
	if err != nil || !agyReviewRegularFile(after) || after.Size() != opened.Size() || !after.ModTime().Equal(opened.ModTime()) {
		return unavailable
	}
	if err := os.WriteFile(filepath.Join(destination, agyTokenName), token, 0600); err != nil {
		return errAgyReviewIsolation
	}
	return nil
}

func (box agyReviewSandbox) run(ctx context.Context, args []string, input string, timeout time.Duration, onLine func(string)) (process.Result, error) {
	mounts := []string{
		"--unshare-all", "--share-net", "--die-with-parent", "--new-session",
		"--clearenv", "--setenv", "HOME", agyReviewHome, "--setenv", "TMPDIR", "/tmp",
		"--setenv", "PATH", "/nonexistent", "--setenv", "AGY_CLI_DISABLE_AUTO_UPDATE", "true",
		"--ro-bind", "/usr/lib", "/usr/lib", "--ro-bind", "/usr/lib64", "/usr/lib64",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
	}
	for _, path := range []string{"/etc/ld.so.cache", "/etc/ssl/certs", "/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf"} {
		mounts = append(mounts, "--ro-bind", path, path)
	}
	mounts = append(mounts, "--dev", "/dev", "--tmpfs", "/tmp",
		"--dir", agyReviewProject, "--chdir", agyReviewProject,
		"--dir", agyReviewHome, "--tmpfs", agyReviewConfig)
	mounts = append(mounts, box.ProfileArgs...)
	mounts = append(mounts, "--ro-bind", box.Binary, "/antigravity", "--remount-ro", "/", "/antigravity")
	return process.Run(ctx, box.Launcher, append(mounts, args...), process.Options{
		Dir: "/", Input: input, Timeout: timeout, KillGroupOnExit: true, OnLine: onLine,
	})
}

func agyReviewPrompt(r Request) (string, error) {
	const maxPatchBytes = 1 << 20
	relDir := filepath.Join("workspaces", ".review")
	dir := filepath.Join(r.Policy.Root, relDir)
	workspace, err := os.OpenRoot(r.Policy.Root)
	if err != nil {
		return "", errors.New("Antigravity独立レビューの差分を開けません")
	}
	defer workspace.Close()
	for _, path := range []string{"workspaces", relDir} {
		info, err := workspace.Lstat(path)
		if err != nil || !info.IsDir() {
			return "", errors.New("Antigravity独立レビューの差分領域が不正です")
		}
	}
	root, err := workspace.OpenRoot(relDir)
	if err != nil {
		return "", errors.New("Antigravity独立レビューの差分を開けません")
	}
	defer root.Close()
	const inlineReview = "この独立レビューで使える資料は、以下の入力に含まれる本文と差分だけです。差分資料の番号は参照用の見出しです。ツール、コマンド、ファイル参照、サブエージェントは呼び出さず、入力の中にある差分を直接読んでください。資料だけで確かめられない条件は、レビュー結果にその旨を記してください。\n\n"
	reviewPrompt := r.Prompt
	var materials strings.Builder
	remaining := int64(maxPatchBytes)
	for index, path := range r.Policy.ReadFiles {
		name, err := filepath.Rel(dir, path)
		if err != nil || !filepath.IsLocal(name) {
			return "", errors.New("Antigravity独立レビューの資料が差分領域外にあります")
		}
		parent, leaf, ok := strings.Cut(name, string(filepath.Separator))
		if !ok || strings.ContainsRune(leaf, filepath.Separator) {
			return "", errors.New("Antigravity独立レビューの差分はジョブの差分領域内に必要です")
		}
		parentInfo, err := root.Lstat(parent)
		if err != nil || !parentInfo.IsDir() {
			return "", errors.New("Antigravity独立レビューのジョブ差分領域が不正です")
		}
		info, err := root.Lstat(name)
		if err != nil || !agyReviewRegularFile(info) {
			return "", errors.New("Antigravity独立レビューの差分は通常ファイルが必要です")
		}
		file, err := root.Open(name)
		if err != nil {
			return "", errors.New("Antigravity独立レビューの差分を開けません")
		}
		opened, err := file.Stat()
		if err != nil || !agyReviewRegularFile(opened) || !os.SameFile(info, opened) {
			file.Close()
			return "", errors.New("Antigravity独立レビューの差分を安全に開けません")
		}
		data, err := io.ReadAll(io.LimitReader(file, remaining+1))
		file.Close()
		remaining -= int64(len(data))
		if err != nil || remaining < 0 {
			return "", errors.New("Antigravity独立レビューの差分を入力上限内で読み込めません")
		}
		label := fmt.Sprintf("差分資料%d", index+1)
		reviewPrompt = strings.ReplaceAll(reviewPrompt, path, label)
		materials.WriteString("\n" + label + "\n")
		materials.Write(data)
	}
	if len(r.Policy.ReadFiles) == 0 {
		return "", errors.New("Antigravity独立レビューの差分がありません")
	}
	return inlineReview + reviewPrompt + "\n" + materials.String(), nil
}

type agyReviewEvent struct {
	Event  string
	JSON   bool
	Result map[string]json.RawMessage
	Step   struct {
		Type     string          `json:"step_type"`
		Tool     json.RawMessage `json:"tool_info"`
		Subagent json.RawMessage `json:"subagent_info"`
	}
	// Diagnostics may appear on the event itself or on its result.
	Diagnostics bool
}

func parseAgyReviewEvent(line string) agyReviewEvent {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(line), &fields) != nil {
		return agyReviewEvent{JSON: json.Valid([]byte(line)), Diagnostics: agyReviewWarning.MatchString(line)}
	}
	event := agyReviewEvent{JSON: true}
	_ = json.Unmarshal(fields["event"], &event.Event)
	_ = json.Unmarshal(fields["result"], &event.Result)
	_ = json.Unmarshal(fields["step_update"], &event.Step)
	for _, payload := range []map[string]json.RawMessage{fields, event.Result} {
		for _, key := range []string{"denied_actions", "deniedActions", "warning", "warnings", "tool_warning", "tool_warnings"} {
			if agyReviewNonempty(payload[key]) {
				event.Diagnostics = true
			}
		}
	}
	return event
}

func (event agyReviewEvent) forbidden() bool {
	if event.JSON {
		switch event.Event {
		case "init", "result":
			if event.Step.Type != "" {
				return true
			}
		case "step_update":
			// Recognized non-tool step types.
			switch event.Step.Type {
			case "user_input", "agent_response", "finish", "system_message", "checkpoint":
			default:
				return true
			}
		default:
			return true
		}
	}
	return event.Diagnostics || agyReviewNonempty(event.Step.Tool) || agyReviewNonempty(event.Step.Subagent)
}

func agyReviewNonempty(field json.RawMessage) bool {
	switch strings.TrimSpace(string(field)) {
	case "", "null", "[]", `""`:
		return false
	}
	return true
}

var agyReviewWarning = regexp.MustCompile(`(?i)\b(deny|denied|warning|warnings)\b`)
var agyReviewAuthRequired = regexp.MustCompile(`(?i)authentication required[.]`)
var errAgyReviewTool = errors.New("Antigravity独立レビューのツール要求、警告、または未許可のイベントを検出しました")

func agyReviewAnswer(r Request, result process.Result, runErr error) (Answer, error) {
	answer := Answer{Elapsed: result.Elapsed, Outcome: "failed"}
	var final map[string]json.RawMessage
	seenResult := false
	forbidden := agyReviewWarning.MatchString(result.Err)
	duplicate := false
	for line := range strings.SplitSeq(result.Out, "\n") {
		event := parseAgyReviewEvent(line)
		if event.forbidden() {
			forbidden = true
		}
		if event.Event == "result" {
			if seenResult {
				duplicate = true
			}
			seenResult = true
			final = event.Result
		}
	}
	if !duplicate && final != nil {
		antigravityMetadata(final, &answer)
	}
	if forbidden {
		return answer, errAgyReviewTool
	}
	if duplicate {
		return answer, errors.New("Antigravity独立レビューの回答が複数あります")
	}
	diagnostic := result
	if final != nil {
		encoded, _ := json.Marshal(final)
		diagnostic.Out = string(encoded)
	}
	if limited := usageFailure(r.Settings.Provider, diagnostic, time.Now()); runErr == nil && limited != nil {
		answer.Outcome = "failed"
		return answer, limited
	}
	if runErr == nil && (result.Code != 0 || string(final["status"]) != `"SUCCESS"`) &&
		(agyReviewAuthRequired.MatchString(diagnostic.Out) || agyReviewAuthRequired.MatchString(result.Err)) {
		return answer, errors.New("Antigravity独立レビューで既存プロファイルのファイル認証が必要です")
	}
	// CLI diagnostics and tool payloads can contain sensitive data.
	result.Out, result.Err = "", ""
	if err := callFailure(&answer, r, result, runErr, nil); err != nil {
		return answer, err
	}
	if string(final["status"]) != `"SUCCESS"` {
		return answer, errors.New("Antigravity独立レビューが正常終了しませんでした")
	}
	var response string
	if json.Unmarshal(final["response"], &response) != nil || strings.TrimSpace(response) == "" {
		return answer, errors.New("Antigravity独立レビューの応答が空です")
	}
	data := final["structured_output"]
	if len(data) == 0 {
		data = agyReviewResponseJSON(response)
	}
	if err := Validate(data, true); err != nil {
		return answer, errors.New("Antigravity独立レビューの回答がレビュースキーマに適合しません")
	}
	answer.JSON = data
	answer.Outcome = "completed"
	return answer, nil
}

// The CLI can repeat the same completed object in response when
// structured_output is absent. Distinct or malformed results are ambiguous.
func agyReviewResponseJSON(response string) json.RawMessage {
	decoder := json.NewDecoder(strings.NewReader(response))
	var first json.RawMessage
	if err := decoder.Decode(&first); err != nil {
		return nil
	}
	for {
		var next json.RawMessage
		err := decoder.Decode(&next)
		if err == io.EOF {
			return first
		}
		if err != nil || !bytes.Equal(first, next) {
			return nil
		}
	}
}
