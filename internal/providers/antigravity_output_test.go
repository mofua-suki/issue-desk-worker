package providers

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
			decoded, err := decodeAntigravity(context.Background(), string(input), &answer)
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

func TestAntigravityTopLevelFailureStatus(t *testing.T) {
	root := t.TempDir()
	tree := filepath.Join(root, "runtime", "tree")
	if err := os.MkdirAll(tree, 0700); err != nil {
		t.Fatal(err)
	}
	policy := Policy{Root: filepath.Join(root, "runtime"), Tree: tree, TokenFile: filepath.Join(root, "private", "token")}
	settings := filepath.Join(root, "agy", "settings.json")
	if err := PrepareAntigravity(settings, policy); err != nil {
		t.Fatal(err)
	}
	secret := strings.Repeat("z", 40)
	exe := filepath.Join(root, "fake-agy")
	output := `{"status":"completed","summary":"answer","error":"` + secret + `"}`
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nprintf '%s\\n' '"+output+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	answer, err := Call(context.Background(), Request{Settings: Settings{Provider: "antigravity", Model: "fixture"}, Policy: policy, Antigravity: exe, AntigravitySettings: settings})
	if err == nil || !strings.Contains(err.Error(), "status=completed") || !strings.Contains(err.Error(), "error=") || !strings.Contains(err.Error(), "[REDACTED]") || strings.Contains(err.Error(), secret) {
		t.Fatalf("answer=%+v err=%v", answer, err)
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
	root := antigravityOutput(`diagnostic
[{"conversation":"conv-2","deniedActions":[{"tool":"Read","path":"/work/a"}]}]`)
	var answer Answer
	antigravityMetadata(root, &answer)
	if answer.Session != "conv-2" || len(answer.Denied) != 1 {
		t.Fatalf("%+v", answer)
	}
	var contract map[string]any
	if err := json.Unmarshal([]byte(antigravityContract(t, "ok")), &contract); err != nil {
		t.Fatal(err)
	}
	contract["unknownCredential"] = "do-not-save"
	data, err := json.Marshal(contract)
	if err != nil {
		t.Fatal(err)
	}
	rootBytes, err := json.Marshal(map[string]any{"result": "before ```json\n" + string(data) + "\n```"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := antigravityResult(context.Background(), antigravityOutput(string(rootBytes)))
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(result, &obj); err != nil || obj["summary"] != "ok" {
		t.Fatalf("result=%s err=%v", result, err)
	}
	if _, found := obj["unknownCredential"]; found {
		t.Fatal("正本に無い項目を残しました")
	}
}

func antigravityContract(t *testing.T, summary string) string {
	t.Helper()
	fixture, err := os.ReadFile("testdata/antigravity/plain.json")
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(fixture, &root); err != nil {
		t.Fatal(err)
	}
	var response string
	if err := json.Unmarshal(root["result"], &response); err != nil {
		t.Fatal(err)
	}
	var contract map[string]any
	if err := json.Unmarshal([]byte(response), &contract); err != nil {
		t.Fatal(err)
	}
	contract["summary"] = summary
	data, err := json.Marshal(contract)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAntigravityOutputDiagnostics(t *testing.T) {
	secret := strings.Repeat("z", 40)
	first, last := antigravityContract(t, "first"), antigravityContract(t, "last")
	outer := strings.TrimSuffix(antigravityContract(t, "outer"), "}") + `,"extra":` + antigravityContract(t, "inner") + `}`
	wrap := func(response string) string {
		b, err := json.Marshal(map[string]any{"status": "SUCCESS", "result": 42, "response": response})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, tc := range []struct {
		name, raw, want string
		failed          bool
	}{
		{"error", `{"status":"ERROR","error":"` + secret + `","message":"failed"}`, "status=ERROR", true},
		{"non-string prior", wrap(antigravityContract(t, "later")), "later", false},
		{"multiple", wrap("before " + first + " then " + last + ` {"status":"completed"}`), "last", false},
		{"real shape", wrap(antigravityContract(t, "real") + "\n"), "real", false},
		{"missing", `{"status":"SUCCESS","response":"start ` + secret + strings.Repeat("x", 1100) + ` end"}`, "start", true},
		{"null prior missing", `{"status":"SUCCESS","result":null,"response":"start ` + secret + ` end"}`, "start", true},
		{"invalid", `not json ` + secret, "not json", true},
		{"many braces", wrap(strings.Repeat("{", 4*1024*1024)), "keys=", true},
		{"search limit", wrap(strings.Repeat(`{"status":"completed"}`, 300)), "上限に達した", true},
		{"outer closes last", wrap(outer), "outer", false},
		{"nested after answer same outer", wrap(`{"answer":` + last + `,"bad":` + strings.Repeat("{", 3000) + strings.Repeat("}", 3000) + `}`), "last", false},
		{"invalid nested after answer", wrap(last + strings.Repeat("{", 3000) + strings.Repeat("}", 3000)), "last", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var answer Answer
			got, err := decodeAntigravity(context.Background(), tc.raw, &answer)
			if (err != nil) != tc.failed {
				t.Fatalf("result=%s err=%v", got, err)
			}
			output := string(got)
			if err != nil {
				output = err.Error()
			}
			if !strings.Contains(output, tc.want) || strings.Contains(output, secret) {
				t.Fatalf("unexpected output %s", output)
			}
			if tc.name == "missing" && (!strings.Contains(output, "keys=response,status") || !strings.Contains(output, "status=SUCCESS") || !strings.Contains(output, "end") || !strings.Contains(output, "[REDACTED]")) {
				t.Fatal(output)
			}
			if !tc.failed {
				if err := Validate(got, false); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "multiple" && strings.Contains(output, "first") {
				t.Fatal(output)
			}
		})
	}
}

func TestAntigravitySearchLimitUsesExhaustedResponse(t *testing.T) {
	secret := "private-response-token"
	response := "response-start " + secret + " " + strings.Repeat(`{"status":"invalid"}`, 300) + " " + secret + " response-end"
	input, err := json.Marshal(map[string]any{"status": "SUCCESS", "result": "short invalid result", "response": response})
	if err != nil {
		t.Fatal(err)
	}
	var answer Answer
	_, err = decodeAntigravity(context.Background(), string(input), &answer, secret)
	if err == nil {
		t.Fatal("expected search limit failure")
	}
	diagnostic := err.Error()
	for _, want := range []string{"上限に達した", "response-start", "response-end", "[REDACTED]"} {
		if !strings.Contains(diagnostic, want) {
			t.Fatalf("missing %q in diagnostic: %s", want, diagnostic)
		}
	}
	if strings.Contains(diagnostic, secret) || strings.Contains(diagnostic, "short invalid result") {
		t.Fatalf("unexpected diagnostic: %s", diagnostic)
	}
}

func TestAntigravityEmptyResponseIsNoAnswer(t *testing.T) {
	var answer Answer
	raw := `{"conversation_id":"382bc148-5ac9-4304-b2ed-02f929ff9971","denied_actions":[{"action":"command","display_name":"RunCommand"}],"duration_seconds":14,"num_turns":1,"response":"","status":"SUCCESS","usage":{}}`
	_, err := decodeAntigravity(context.Background(), raw, &answer)
	if !errors.Is(err, ErrAntigravityNoAnswer) || !strings.Contains(err.Error(), "応答エラー: Antigravityの構造化回答を確認できません: keys=") || len(answer.Denied) != 1 {
		t.Fatal(err, answer.Denied)
	}
}
