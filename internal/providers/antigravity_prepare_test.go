package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestPrepareAntigravityKeepsAuthenticationAndEnforcesProtection(t *testing.T) {
	root := t.TempDir()
	for key, dir := range map[string]string{"HOME": "home", "CODEX_HOME": "codex", "CLAUDE_CONFIG_DIR": "claude"} {
		path := filepath.Join(root, dir)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, path)
	}
	configured := filepath.Join(root, "configured")
	if err := os.Mkdir(configured, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(configured, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ISSUE_DESK_AGY_DIR", link)
	file := filepath.Join(root, "agy", "settings.json")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(file, []byte(`{"custom":true,"modelProvider":"credits","toolPermission":"allow","permissions":{"allow":["command(*)"],"ask":["read_file(*)"]},"allowNonWorkspaceAccess":true,"enableTerminalSandbox":false,"trustedWorkspaces":["/"]}`), 0600)
	auth := filepath.Join(root, "agy", "auth.json")
	_ = os.WriteFile(auth, []byte("untouched"), 0600)
	p := Policy{Root: filepath.Join(root, "runtime"), TokenFile: filepath.Join(root, "private", "token")}
	dirs := []string{filepath.Dir(p.TokenFile), filepath.Join(p.Root, "state"), filepath.Join(p.Root, "control"), filepath.Join(root, "home"), filepath.Join(root, "codex"), filepath.Join(root, "claude"), filepath.Dir(file)}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := PrepareAntigravity(file, p); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(file)
	var cfg map[string]any
	_ = json.Unmarshal(raw, &cfg)
	if cfg["custom"] != true || cfg["modelProvider"] != nil || cfg["toolPermission"] != nil {
		t.Fatal(cfg)
	}
	request := Request{AntigravitySettings: file, Policy: p}
	if err := checkAntigravity(request); err != nil {
		t.Fatal(err)
	}
	permissions := cfg["permissions"].(map[string]any)
	// Nothing the run may do widens: no allow or ask rule survives, access stays
	// inside the workspace root and commands stay sandboxed.
	trusted, _ := cfg["trustedWorkspaces"].([]any)
	if len(permissions) != 1 || cfg["allowNonWorkspaceAccess"] != false || cfg["enableTerminalSandbox"] != true || len(trusted) != 1 || trusted[0] != filepath.Join(p.Root, "workspaces") {
		t.Fatalf("settings widened: %s", raw)
	}
	rules := permissions["deny"].([]any)
	valid := regexp.MustCompile(`^(command|read_file|write_file)\([^()]+\)$`)
	have := map[string]bool{}
	for _, rule := range rules {
		value, ok := rule.(string)
		if !ok || !valid.MatchString(value) {
			t.Fatalf("invalid deny rule: %v", rule)
		}
		have[value] = true
	}
	required := []string{"command(*)"}
	for _, dir := range append(dirs, "/data/agy", configured) {
		for _, action := range []string{"read_file", "write_file"} {
			required = append(required, action+"("+filepath.ToSlash(filepath.Clean(dir))+")")
		}
	}
	for _, rule := range required {
		if !have[rule] {
			t.Fatalf("missing deny rule %s", rule)
		}
		filtered := make([]any, 0, len(rules))
		for _, value := range rules {
			if value != rule {
				filtered = append(filtered, value)
			}
		}
		permissions["deny"] = filtered
		modified, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, modified, 0600); err != nil {
			t.Fatal(err)
		}
		if err := checkAntigravity(request); err == nil {
			t.Fatalf("accepted missing deny rule %s", rule)
		}
	}
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(auth)
	if string(a) != "untouched" {
		t.Fatal("認証を変更しました")
	}
	for _, value := range []string{"", "unset"} {
		t.Setenv("ISSUE_DESK_AGY_DIR", "")
		if value == "unset" {
			if err := os.Unsetenv("ISSUE_DESK_AGY_DIR"); err != nil {
				t.Fatal(err)
			}
		}
		if err := PrepareAntigravity(file, p); err != nil {
			t.Fatal(err)
		}
		if err := checkAntigravity(request); err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(auth)
		if err != nil || string(content) != "untouched" {
			t.Fatal("authentication changed", err)
		}
	}
	stat, _ := os.Stat(file)
	if stat.Mode().Perm() != 0600 {
		t.Fatal(stat.Mode())
	}
}
func TestPrepareAntigravityRejectsWorkspaceCoveringFolder(t *testing.T) {
	root := t.TempDir()
	if err := PrepareAntigravity(filepath.Join(root, "settings.json"), Policy{Root: root, TokenFile: filepath.Join(root, "private", "token")}); err == nil {
		t.Fatal("作業領域を覆う拒否を保存しました")
	}
}

func TestAntigravityReviewSettingsProtectResolvedProfile(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	profiles := filepath.Join(root, "profiles")
	for _, dir := range []string{home, profiles} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(profiles, filepath.Join(home, ".gemini")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ISSUE_DESK_AGY_DIR", "")
	policy := Policy{
		Root:      filepath.Join(root, "runtime"),
		TokenFile: filepath.Join(root, "private", "worker-token"),
	}
	alias := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	if err := PrepareAntigravity(alias, policy); err != nil {
		t.Fatal(err)
	}
	settings, err := filepath.EvalSymlinks(alias)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := antigravityConfig(Request{AntigravitySettings: settings, Policy: policy}); err != nil {
		t.Fatalf("the independent review rejected prepared settings at the resolved path: %v", err)
	}
}
