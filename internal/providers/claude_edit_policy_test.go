package providers

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// claudeDecision applies Claude Code's documented order to a file tool call
// under --permission-mode dontAsk: a matching deny rule wins, then a matching
// allow rule, and anything left would prompt, which dontAsk denies. It does
// not model the CLI's own protected paths such as .git and .claude, which
// Claude Code keeps denying whatever the allow rules say.
func claudeDecision(t *testing.T, settings, tool, file string) bool {
	t.Helper()
	var cfg struct {
		Permissions struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(settings), &cfg); err != nil {
		t.Fatal(err)
	}
	// Edit rules apply to every built-in tool that edits files, Write included.
	matches := func(rule string) bool {
		name := tool
		if tool == "Write" && strings.HasPrefix(rule, "Edit") {
			name = "Edit"
		}
		if rule == name {
			return true
		}
		if !strings.HasPrefix(rule, name+"(//") || !strings.HasSuffix(rule, ")") {
			return false
		}
		target := rule[len(name)+2 : len(rule)-1]
		if dir, ok := strings.CutSuffix(target, "/**"); ok {
			return strings.HasPrefix(file, dir+"/")
		}
		return file == target
	}
	for _, rule := range cfg.Permissions.Deny {
		if matches(rule) {
			return false
		}
	}
	for _, rule := range cfg.Permissions.Allow {
		if matches(rule) {
			return true
		}
	}
	return false
}

func TestClaudeImplementationMayEditOnlyItsWorkTree(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "claude"))
	tree := filepath.Join(root, "runtime", "workspaces", "owner__repo", "job-1")
	notes := filepath.Join(tree, "notes.md")
	policy := Policy{Root: filepath.Join(root, "runtime"), Tree: tree, TokenFile: filepath.Join(root, "private", "token"), ReadFiles: []string{notes}}
	settings := policy.ClaudeSettings()
	for _, tool := range []string{"Edit", "Write"} {
		for _, file := range []string{filepath.Join(tree, "server", "validation.go"), filepath.Join(tree, ".claude-staged", ".claude", "skills", "x", "SKILL.md")} {
			if !claudeDecision(t, settings, tool, file) {
				t.Errorf("%s denied in the work tree: %s", tool, file)
			}
		}
		for _, file := range []string{
			filepath.Join(tree, ".git", "config"),
			notes,
			filepath.Join(root, "private", "token"),
			filepath.Join(root, "runtime", "state", "job-1.json"),
			filepath.Join(root, "runtime", "control", "repos", "x.git", "HEAD"),
			filepath.Join(root, "runtime", "workspaces", "owner__repo", "job-2", "a.go"),
			filepath.Join(home, ".bashrc"),
			filepath.Join(root, "codex", "auth.json"),
			filepath.Join(root, "claude", ".credentials.json"),
			"/etc/passwd",
		} {
			if claudeDecision(t, settings, tool, file) {
				t.Errorf("%s allowed outside the editable tree: %s", tool, file)
			}
		}
	}
	readOnly := policy
	readOnly.ReadOnly = true
	if claudeDecision(t, readOnly.ClaudeSettings(), "Edit", filepath.Join(tree, "a.go")) || strings.Contains(readOnly.ClaudeSettings(), `"allow"`) {
		t.Fatal("read-only Claude may edit")
	}
	for _, p := range []Policy{{}, {Tree: "/"}} {
		if strings.Contains(p.ClaudeSettings(), `"allow"`) {
			t.Fatalf("allow without a work tree: %q", p.Tree)
		}
	}
}

func TestClaudeImplementationRefusesTreeUnderProtectedFolder(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	tree := filepath.Join(root, "runtime", "workspaces", "owner__repo", "job-1")
	r := Request{Settings: Settings{Provider: "claude", Model: "m", Effort: "medium"}, Claude: "/bin/true", Policy: Policy{Root: filepath.Join(root, "runtime"), Tree: tree, TokenFile: filepath.Join(t.TempDir(), "token")}}
	if _, err := commandFor(r, "", ""); err == nil || !strings.Contains(err.Error(), "作業ツリーを覆って") {
		t.Fatalf("covered tree accepted: %v", err)
	}
	r.Policy.ReadOnly = true
	if _, err := commandFor(r, "", ""); err != nil {
		t.Fatalf("read-only call refused: %v", err)
	}
}
