package providers

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAntigravityReviewSyntheticCLI(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(root, "profile")
	settings := filepath.Join(profile, "settings.json")
	oldHistory := filepath.Join(profile, "brain", "old-review")
	patch := filepath.Join(root, "workspaces", ".review", "1", "diff.patch")
	temp := filepath.Join(root, "temp")
	for _, dir := range []string{filepath.Join(profile, "brain"), filepath.Dir(patch), temp} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, data := range map[string]string{
		filepath.Join(profile, agyTokenName): "synthetic marker",
		patch:                                "+synthetic change\n",
		oldHistory:                           "old review",
	} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	policy := Policy{Root: root, Temp: temp, ReadFiles: []string{patch}, ReadOnly: true}
	if err := PrepareAntigravity(settings, policy); err != nil {
		t.Fatal(err)
	}

	originalSettings, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}

	const result = `{"event":"result","result":{"status":"SUCCESS","response":"synthetic response","usage":{"input_tokens":7,"output_tokens":3},"structured_output":` + agyFixtureAnswer + `}}`
	// Record the actual subprocess arguments and return synthetic CLI protocol
	// events. This fixture tests the invocation, not kernel isolation.
	script := `#!/bin/sh
set -eu
for last do :; done
case "$last" in
  --version) printf '%s\n' 1.5.13; exit ;;
esac
printf '%s\0' "$@" > "$0.args"
while [ "$1" != --bind ]; do shift; done
review_profile=$2
[ "$3" = /home/node/.gemini/antigravity-cli ]
[ "$4" = --ro-bind ]
[ "$5" = "$review_profile/settings.json" ]
[ "$6" = /home/node/.gemini/antigravity-cli/settings.json ]
[ "$7" = --dir ]
[ "$8" = /home/node/.gemini/config/agents ]
[ "$9" = --ro-bind ]
grep -qx 'tools: \[\]' "${10}"
[ "${11}" = /home/node/.gemini/config/agents/issue-desk-read-only-review.md ]
[ -s "$review_profile/settings.json" ]
cp "$review_profile/settings.json" "$0.settings"
[ "$(cat "$review_profile/antigravity-oauth-token")" = 'synthetic marker' ]
set -- "$review_profile"/*
[ "$#" -eq 2 ]
printf '%s' refreshed > "$review_profile/antigravity-oauth-token"
mkdir "$review_profile/brain"
IFS= read -r input
case "$input" in
  *'/workspaces/.review/'*) exit 4 ;;
  *'+synthetic change'*) ;;
  *) exit 3 ;;
esac
case "$input" in
  *'tool-request'*)
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"tool","tool_info":{"name":"read_file"}}}'
    exec /bin/sleep 60 ;;
  *'unknown-event'*)
    printf '%s\n' '{"event":"unexpected"}'
    exec /bin/sleep 60 ;;
  *'unknown-step'*)
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"unexpected"}}'
    exec /bin/sleep 60 ;;
  *'auth-required'*)
    printf '%s\n' 'Authentication required. Please visit the URL to log in: fixture-diagnostic' >&2
    exit 78 ;;
esac
printf '%s\n' '{"event":"init"}' '{"event":"step_update","step_update":{"step_type":"agent_response"}}' '` + result + `'
`
	launcher := filepath.Join(root, "fixture")
	if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	box := agyReviewSandbox{Launcher: launcher, Binary: filepath.Join(root, "synthetic-cli")}
	request := Request{Review: true, Settings: Settings{Provider: "antigravity", Model: "fixture"}, Policy: policy,
		AntigravitySettings: settings, Session: "existing-session", Timeout: 10 * time.Second,
		Prompt: "review " + patch}
	answer, err := runAntigravityReview(t.Context(), request, box, profile)
	if err != nil || string(answer.JSON) != agyFixtureAnswer || answer.Session != "" {
		t.Fatalf("synthetic review failed: outcome=%q err=%v", answer.Outcome, err)
	}
	settingsData, err := os.ReadFile(launcher + ".settings")
	if err != nil {
		t.Fatal(err)
	}
	var reviewSettings struct {
		Permissions struct {
			Deny []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(settingsData, &reviewSettings); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"command": true, "read_file": true, "write_file": true, "unsandboxed": true, "mcp": true, "read_url": true, "execute_url": true}
	for _, rule := range reviewSettings.Permissions.Deny {
		action, target, ok := strings.Cut(rule, "(")
		if !ok || !allowed[action] || !strings.HasSuffix(target, ")") || len(target) < 2 || strings.ContainsAny(strings.TrimSuffix(target, ")"), "()") {
			t.Fatalf("invalid review deny rule: %q", rule)
		}
	}
	for action := range allowed {
		if !slices.Contains(reviewSettings.Permissions.Deny, action+"(*)") {
			t.Errorf("review does not deny %s", action)
		}
	}
	if answer.Usage.Input == nil || *answer.Usage.Input != 7 || answer.Usage.Output == nil || *answer.Usage.Output != 3 {
		t.Fatal("review usage was not captured")
	}
	raw, err := os.ReadFile(launcher + ".args")
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	includes := func(want ...string) {
		t.Helper()
		for i := range args {
			if len(args)-i >= len(want) && slices.Equal(args[i:i+len(want)], want) {
				return
			}
		}
		t.Errorf("review command is missing %q", want)
	}
	includes("--unshare-all", "--share-net", "--die-with-parent", "--new-session", "--clearenv")
	includes("--setenv", "PATH", "/nonexistent")
	includes("--tmpfs", "/tmp")
	includes("--chdir", "/workspace")
	includes("--tmpfs", "/home/node/.gemini/config")
	includes("--ro-bind", box.Binary, "/antigravity", "--remount-ro", "/", "/antigravity")
	includes("--model", "fixture", "--agent", agyReviewAgent, "--new-project", "--disable-slash-commands", "--json-schema", string(Schema(true)))
	bind := slices.Index(args, "--bind")
	if bind < 0 || args[bind+1] == profile || filepath.Dir(filepath.Dir(args[bind+1])) != temp {
		t.Fatal("review did not use a fresh profile")
	}
	if _, err := os.Stat(args[bind+1]); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("review profile was not removed")
	}
	for path, want := range map[string]string{
		filepath.Join(profile, agyTokenName): "synthetic marker",
		settings:                             string(originalSettings),
		oldHistory:                           "old review",
	} {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatal("source profile changed")
		}
	}
	for _, excluded := range []string{profile, settings, "--proc", "--continue", "--conversation", request.Session, patch, "/state", "/data/codex", "/data/claude"} {
		if slices.Contains(args, excluded) {
			t.Errorf("review command exposes %q", excluded)
		}
	}

	for _, prompt := range []string{"tool-request", "unknown-event", "unknown-step"} {
		t.Run(prompt+" stops the running review", func(t *testing.T) {
			request := request
			request.Prompt = prompt
			answer, err := runAntigravityReview(t.Context(), request, box, profile)
			if !errors.Is(err, errAgyReviewTool) || answer.Elapsed >= request.Timeout || len(answer.JSON) != 0 {
				t.Fatalf("forbidden event did not stop the review: %v (%s)", err, answer.Elapsed)
			}
		})
	}
	t.Run("authentication refusal hides CLI diagnostics", func(t *testing.T) {
		request := request
		request.Prompt = "auth-required"
		answer, err := runAntigravityReview(t.Context(), request, box, profile)
		if err == nil || len(answer.JSON) != 0 || !strings.Contains(err.Error(), "ファイル認証") ||
			strings.Contains(err.Error(), "fixture-diagnostic") {
			t.Fatal("authentication refusal did not return a safe reason")
		}
	})
	t.Run("unsafe authentication file prevents review", func(t *testing.T) {
		for _, kind := range []string{"missing", "empty", "symlink", "hardlink", "oversized"} {
			t.Run(kind, func(t *testing.T) {
				source := t.TempDir()
				token := filepath.Join(source, agyTokenName)
				original := filepath.Join(profile, agyTokenName)
				var err error
				switch kind {
				case "empty":
					err = os.WriteFile(token, nil, 0600)
				case "symlink":
					err = os.Symlink(original, token)
				case "hardlink":
					err = os.Link(original, token)
				case "oversized":
					err = os.WriteFile(token, make([]byte, (1<<20)+1), 0600)
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(launcher + ".args"); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				answer, err := runAntigravityReview(t.Context(), request, box, source)
				if err == nil || len(answer.JSON) != 0 {
					t.Fatal("unsafe authentication file was accepted")
				}
				if _, err := os.Stat(launcher + ".args"); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("review CLI received a request with an unsafe authentication file")
				}
			})
		}
	})
	t.Run("missing isolation rejects review", func(t *testing.T) {
		box := box
		box.Launcher = filepath.Join(root, "missing")
		answer, err := runAntigravityReview(t.Context(), request, box, profile)
		if !errors.Is(err, errAgyReviewIsolation) || len(answer.JSON) != 0 {
			t.Fatalf("missing sandbox did not reject review: %v", err)
		}
	})
	t.Run("linked evidence rejects review", func(t *testing.T) {
		link := filepath.Join(filepath.Dir(patch), "linked.patch")
		if err := os.Symlink(patch, link); err != nil {
			t.Fatal(err)
		}
		request := request
		request.Policy.ReadFiles = []string{link}
		answer, err := runAntigravityReview(t.Context(), request, box, profile)
		if err == nil || len(answer.JSON) != 0 {
			t.Fatal("review accepted linked evidence")
		}
	})
}
