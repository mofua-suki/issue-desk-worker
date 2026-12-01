package process

import (
	"reflect"
	"strings"
	"testing"
)

func TestRunInheritsOnlyCleanEnvironment(t *testing.T) {
	const allowed = "PATH HOME LANG LC_ALL TZ TMPDIR CODEX_HOME CLAUDE_CONFIG_DIR"
	want := map[string]string{"WORKER_TEST_EXPLICIT": "synthetic override"}
	for _, key := range strings.Fields(allowed) {
		value := "synthetic " + key
		t.Setenv(key, value)
		want[key] = value
	}
	t.Setenv("WORKER_TEST_EXPLICIT", "synthetic parent")
	t.Setenv("WORKER_TEST_UNLISTED", "synthetic unlisted")

	result, err := Run(t.Context(), "/usr/bin/env", []string{"-0"}, Options{
		Env: map[string]string{"WORKER_TEST_EXPLICIT": want["WORKER_TEST_EXPLICIT"]},
	})
	if err != nil || result.Code != 0 {
		t.Fatalf("environment probe failed: exit=%d err=%v", result.Code, err)
	}
	got := map[string]string{}
	for _, entry := range strings.Split(strings.TrimSuffix(result.Out, "\x00"), "\x00") {
		key, value, _ := strings.Cut(entry, "=")
		got[key] = value
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("child environment does not match the CleanEnv allowlist and explicit override")
	}
}
