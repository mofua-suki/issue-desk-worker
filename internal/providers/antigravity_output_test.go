package providers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestAntigravityImplementationFields(t *testing.T) {
	fixture, err := os.ReadFile("testdata/antigravity/plain.json")
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(fixture, &root); err != nil {
		t.Fatal(err)
	}
	var original string
	if err := json.Unmarshal(root["result"], &original); err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(original), &result); err != nil {
		t.Fatal(err)
	}
	result["deleteFiles"] = []any{"obsolete.txt"}
	result["addDependencies"] = []any{map[string]any{"name": "example", "version": "1.2.3", "dev": true}}
	result["scopeExtensions"] = []any{map[string]any{"path": "extra.go", "reason": "required"}}
	resultJSON, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"structured_output", "result"} {
		t.Run(format, func(t *testing.T) {
			var value any = json.RawMessage(resultJSON)
			if format == "result" {
				value = string(resultJSON)
			}
			input, err := json.Marshal(map[string]any{format: value})
			if err != nil {
				t.Fatal(err)
			}
			var answer Answer
			decoded, err := decodeAntigravity(string(input), &answer)
			if err != nil {
				t.Fatal(err)
			}
			if err := Validate(decoded, false); err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(decoded, &got); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"deleteFiles", "addDependencies", "scopeExtensions"} {
				if !reflect.DeepEqual(got[key], result[key]) {
					t.Errorf("%s: got %v, want %v", key, got[key], result[key])
				}
			}
		})
	}
}

func TestAntigravityFailureSession(t *testing.T) {
	for _, tc := range []struct{ name, session, want string }{
		{"new", "", "conv-output"}, {"existing", "conv-existing", "conv-existing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tree := filepath.Join(root, "runtime", "workspaces", "job")
			if err := os.MkdirAll(tree, 0700); err != nil {
				t.Fatal(err)
			}
			policy := Policy{Root: filepath.Join(root, "runtime"), Tree: tree, TokenFile: filepath.Join(root, "private", "token")}
			settings := filepath.Join(root, "agy", "settings.json")
			if err := PrepareAntigravity(settings, policy); err != nil {
				t.Fatal(err)
			}
			exe := filepath.Join(root, "fake-agy")
			if err := os.WriteFile(exe, []byte("#!/bin/sh\nprintf '%s\\n' '{\"conversation_id\":\"conv-output\"}'\nexit 1\n"), 0700); err != nil {
				t.Fatal(err)
			}
			a, err := Call(context.Background(), Request{Settings: Settings{Provider: "antigravity", Model: "fixture"}, Policy: policy, Antigravity: exe, AntigravitySettings: settings, Session: tc.session, Timeout: time.Second})
			if err == nil || a.Session != tc.want {
				t.Fatalf("session=%q error=%v, want %q and error", a.Session, err, tc.want)
			}
		})
	}
}

func TestLegacyAntigravityReplyContract(t *testing.T) {
	for _, name := range []string{"plain", "fenced", "metadata"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			tree := filepath.Join(root, "runtime", "workspaces", "job")
			if e := os.MkdirAll(tree, 0700); e != nil {
				t.Fatal(e)
			}
			policy := Policy{Root: filepath.Join(root, "runtime"), Tree: tree, TokenFile: filepath.Join(root, "private", "token")}
			settings := filepath.Join(root, "agy", "settings.json")
			if e := PrepareAntigravity(settings, policy); e != nil {
				t.Fatal(e)
			}
			fixture, e := filepath.Abs("testdata/antigravity/" + name + ".json")
			if e != nil {
				t.Fatal(e)
			}
			exe := filepath.Join(root, "fake-agy")
			if e := os.WriteFile(exe, []byte("#!/bin/sh\nexec /bin/cat '"+fixture+"'\n"), 0700); e != nil {
				t.Fatal(e)
			}
			a, e := Call(context.Background(), Request{Settings: Settings{Provider: "antigravity", Model: "fixture"}, Policy: policy, Antigravity: exe, AntigravitySettings: settings, Timeout: time.Second})
			if e != nil {
				t.Fatal("旧標準応答を拒否しました", e)
			}
			if a.Usage.Input == nil || *a.Usage.Input != 1200 || a.Usage.Output == nil || *a.Usage.Output != 340 || a.Usage.Cached == nil || *a.Usage.Cached != 800 {
				t.Fatal("旧usageを失いました", a.Usage)
			}
			if a.Session != "conv-1" {
				t.Fatal(a.Session)
			}
		})
	}
}
func TestAntigravityMetadataAndResultBoundaries(t *testing.T) {
	root := antigravityOutput("diagnostic\n[{\"conversation\":\"conv-2\",\"deniedActions\":[{\"tool\":\"Read\",\"path\":\"/work/a\"}],\"text\":\"before ```json\\n{\\\"status\\\":\\\"question\\\",\\\"summary\\\":\\\"help\\\"}\\n```\"}]")
	var answer Answer
	antigravityMetadata(root, &answer)
	if answer.Session != "conv-2" || len(answer.Denied) != 1 {
		t.Fatalf("%+v", answer)
	}
	result := antigravityResult(root)
	var obj map[string]any
	if json.Unmarshal(result, &obj) != nil || obj["status"] != "question" {
		t.Fatalf("%s", result)
	}
	root = antigravityOutput(`{"result":"quoted {\"status\":\"completed\",\"summary\":\"ok\",\"unknownCredential\":\"do-not-save\"}"}`)
	result = antigravityResult(root)
	if json.Unmarshal(result, &obj) != nil {
		t.Fatal(string(result))
	}
	if _, found := obj["unknownCredential"]; found {
		t.Fatal("正本に無い項目を残しました")
	}
}
