package fleetconfig

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"issue-desk-worker/internal/intake"
	"issue-desk-worker/internal/providers"
)

func TestAntigravityTierSelection(t *testing.T) {
	raw := `{"git":"git","codex":"codex","claude":"claude","giteaUrl":"https://example.invalid","runtimeDir":"/tmp/runtime","workerTokenFile":"token","model":"codex-default","claudeModel":"claude-default","reasoningEffort":"medium","antigravity":{"command":"agy","settingsFile":"settings","model":"agy-default"},"implementation":{"tiers":{"light":{"antigravityModel":"agy-light","model":"codex-light","claudeModel":"claude-light","reasoningEffort":"low"},"standard":{"antigravityModel":"agy-standard"},"heavy":{"antigravityModel":"agy-heavy","reasoningEffort":"high"},"unknown":{"antigravityModel":"agy-unknown"}}}}`
	c, err := Decode(intake.ConfigSnapshot{Config: json.RawMessage(raw)}, "host")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ tier, want string }{{"light", "agy-light"}, {"standard", "agy-standard"}, {"heavy", "agy-heavy"}, {"", "agy-default"}, {"unknown", "agy-default"}, {"missing", "agy-default"}} {
		t.Run(tc.tier, func(t *testing.T) {
			p, model, _, err := c.SettingsFor("antigravity", tc.tier, false)
			if err != nil || p != "antigravity" || model != tc.want {
				t.Fatalf("%s %s %v", p, model, err)
			}
		})
	}
	for _, tc := range []struct{ provider, model, effort string }{{"claude", "claude-light", "low"}, {"codex", "codex-light", "low"}} {
		p, m, e, err := c.SettingsFor(tc.provider, "light", false)
		if err != nil || p != tc.provider || m != tc.model || e != tc.effort {
			t.Fatalf("%s %s %s %v", p, m, e, err)
		}
	}
	_, m, _, err := c.ReviewSettings("antigravity", "light")
	if err != nil || m != "agy-default" {
		t.Fatalf("review: %s %v", m, err)
	}
	c.Settings = map[string]Setting{"providerDisable.antigravity": {Until: time.Now().Add(time.Hour)}}
	p, m, e, err := c.SettingsFor("antigravity", "light", false)
	if err != nil || p != "codex" || m != "codex-light" || e != "low" {
		t.Fatalf("fallback: %s %s %s %v", p, m, e, err)
	}
	c.Settings = map[string]Setting{"providerDisable.codex": {Until: time.Now().Add(time.Hour)}}
	c.Claude = ""
	p, m, _, err = c.SettingsFor("codex", "heavy", false)
	if err != nil || p != "antigravity" || m != "agy-heavy" {
		t.Fatalf("fallback to antigravity: %s %s %v", p, m, err)
	}
	old := strings.ReplaceAll(raw, `"antigravityModel":"agy-light",`, "")
	oldConfig, err := Decode(intake.ConfigSnapshot{Config: json.RawMessage(old)}, "host")
	if err != nil {
		t.Fatal(err)
	}
	_, m, _, err = oldConfig.SettingsFor("antigravity", "light", false)
	if err != nil || m != "agy-default" {
		t.Fatalf("old config: %s %v", m, err)
	}
	empty := strings.Replace(raw, `"antigravityModel":"agy-light"`, `"antigravityModel":""`, 1)
	emptyConfig, err := Decode(intake.ConfigSnapshot{Config: json.RawMessage(empty)}, "host")
	if err != nil {
		t.Fatal(err)
	}
	_, m, _, err = emptyConfig.SettingsFor("antigravity", "light", false)
	if err != nil || m != "agy-default" {
		t.Fatalf("empty model: %s %v", m, err)
	}

	root := t.TempDir()
	tree := filepath.Join(root, "runtime", "workspaces", "job")
	if err := os.MkdirAll(tree, 0700); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(root, "args")
	exe := filepath.Join(root, "agy")
	answer := `{"status":"completed","summary":"fixture","incomplete":null,"prerequisiteMissing":null,"questions":[],"tests":[],"unverified":[],"unverifiedKinds":[],"followupIssues":[],"acceptanceTransfers":[],"selfCheck":[],"prevention":{"kind":"test","detail":"fixture"},"assumptions":[],"similar":{"searched":"fixture","found":[],"handled":"fixture","guard":"fixture"}}`
	output, err := json.Marshal(map[string]string{"result": answer})
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\nprintf '%s\\n' '" + string(output) + "'\n"
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	policy := providers.Policy{Root: filepath.Join(root, "runtime"), Tree: tree, TokenFile: filepath.Join(root, "private", "token")}
	settingsFile := filepath.Join(root, "profile", "settings.json")
	if err := providers.PrepareAntigravity(settingsFile, policy); err != nil {
		t.Fatal(err)
	}
	p, m, e, err = oldConfig.SettingsFor("antigravity", "heavy", false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = providers.Call(context.Background(), providers.Request{Settings: providers.Settings{Provider: p, Model: m, Effort: e}, Policy: policy, Antigravity: exe, AntigravitySettings: settingsFile})
	if err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(args)), "\n")
	found := false
	for i, arg := range lines {
		if arg == "--model" && i+1 < len(lines) && lines[i+1] == "agy-heavy" {
			found = true
		}
		if strings.Contains(arg, "effort") {
			t.Fatalf("unexpected effort argument: %q", arg)
		}
	}
	if !found {
		t.Fatalf("model argument missing: %q", lines)
	}
}

func TestDecodeConfigIgnoresReviewRoundLimit(t *testing.T) {
	for _, tc := range []struct {
		name, field string
	}{
		{"omitted", ""},
		{"zero", `,"reviewRoundLimit":0`},
		{"negative", `,"reviewRoundLimit":-1`},
		{"above former range", `,"reviewRoundLimit":101`},
		{"large", `,"reviewRoundLimit":2147483647`},
		{"overflow", `,"reviewRoundLimit":1e20`},
		{"fraction", `,"reviewRoundLimit":2.5`},
		{"string", `,"reviewRoundLimit":"x"`},
		{"object", `,"reviewRoundLimit":{"nested":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := fmt.Sprintf(`{"git":"git","codex":"codex","giteaUrl":"https://example.invalid","runtimeDir":"/tmp/runtime","workerTokenFile":"token","assignments":{"implementationRunLimit":4,"implementationUsageLimit":8000000%s}}`, tc.field)
			got, err := Decode(intake.ConfigSnapshot{Config: json.RawMessage(config)}, "host")
			if err != nil {
				t.Fatal(err)
			}
			if got.Assignments.ImplementationRunLimit != 4 || got.Assignments.ImplementationUsageLimit != 8000000 {
				t.Fatalf("unexpected assignments: %+v", got.Assignments)
			}
		})
	}
}

func TestReviewNotesBoundsAndInvalidShapes(t *testing.T) {
	config := json.RawMessage(`{"git":"git","codex":"codex","giteaUrl":"https://example.invalid","runtimeDir":"/tmp/runtime","workerTokenFile":"token"}`)
	cases := []string{`null`, `[]`, `{"r":{}}`, `{"r":[{"kind":"x"}]}`, `{"r":[null]}`, `{"r":[{"kind":"x","text":4}]}`, `{"r":[{"kind":"x","text":"有効"},{"kind":3,"text":"不正"}]}`}
	for _, raw := range cases {
		c, err := Decode(intake.ConfigSnapshot{Config: config, ReviewNotes: json.RawMessage(raw)}, "host")
		if err != nil || len(c.ReviewNotesFor("r")) != 0 {
			t.Fatalf("%s: %v", raw, err)
		}
	}
	notes := make([]map[string]string, 6)
	for i := range notes {
		notes[i] = map[string]string{"kind": "種類", "text": strings.Repeat("あ", 1500)}
	}
	raw, _ := json.Marshal(map[string]any{"r": notes})
	c, err := Decode(intake.ConfigSnapshot{Config: config, ReviewNotes: raw}, "host")
	if err != nil {
		t.Fatal(err)
	}
	got := c.ReviewNotesFor("r")
	total := 0
	for _, n := range got {
		size := len([]rune(n.Kind)) + len([]rune(n.Text))
		if size > 1000 {
			t.Fatal(size)
		}
		total += size
	}
	if len(got) != 4 || total != 4000 || len([]rune(got[0].Text)) != 998 {
		t.Fatal(got, total)
	}
}

// 書き間違えた役割は、実装の仕事を引き受けずに断る。正しい役割（空・implementation）は通す。
func TestDecodeRefusesUnknownHostRole(t *testing.T) {
	for role, ok := range map[string]bool{"": true, "implementation": true, "test_only": false, "Test-Only": false} {
		raw := json.RawMessage(`{"git":"/usr/bin/git","codex":"/usr/bin/codex","giteaUrl":"https://git.invalid","runtimeDir":"/runtime","workerTokenFile":"/token","assignments":{"hostRoles":{"pc":"` + role + `"}}}`)
		_, err := Decode(intake.ConfigSnapshot{Version: "v", ConfigurationVersion: "c", SettingsVersion: "s", Config: raw}, "pc")
		if ok && err != nil || !ok && (err == nil || !strings.Contains(err.Error(), role)) {
			t.Errorf("%q: %v", role, err)
		}
	}
}
