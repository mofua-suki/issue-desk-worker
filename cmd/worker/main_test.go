package main

import (
	"encoding/json"
	"io"
	"strings"

	"os"
	"path/filepath"
	"testing"
)

func TestRunRequiresTokenBeforeNetwork(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.local.json")
	if err := os.WriteFile(file, []byte(`{"serverUrl":"https://unreachable.invalid","serverTokenFile":"missing-token","workerId":"test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"run", "--config", file}); err == nil || !strings.Contains(err.Error(), "PC別トークン") {
		t.Fatalf("実行器なしでトークン読取や接続を開始しました: %v", err)
	}
}

func TestVersionCapabilitiesAndDefault(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"version"}, "issue-desk-worker " + revision + "\n"},
		{[]string{"version", "--capabilities"}, "{\"providersFileVersion\":1}\n"},
	} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		old := os.Stdout
		os.Stdout = w
		err = run(tc.args)
		w.Close()
		os.Stdout = old
		data, readErr := io.ReadAll(r)
		r.Close()
		if err != nil || readErr != nil {
			t.Fatalf("args=%v output=%q err=%v read=%v", tc.args, data, err, readErr)
		}
		if len(tc.args) == 1 {
			if string(data) != tc.want {
				t.Fatalf("version output=%q", data)
			}
		} else {
			var capabilities map[string]any
			if err := json.Unmarshal(data, &capabilities); err != nil || capabilities["providersFileVersion"] != float64(1) {
				t.Fatalf("capabilities=%s err=%v", data, err)
			}
		}
	}
}

func TestBothEntrancesRejectInvalidProviderFiles(t *testing.T) {
	for _, mode := range []string{"check", "run"} {
		for _, data := range []string{"null", "[]", `["codex","codex"]`, `["unknown"]`, "{"} {
			t.Run(mode+data, func(t *testing.T) {
				dir := t.TempDir()
				file := filepath.Join(dir, "config.local.json")
				if err := os.WriteFile(file, []byte(`{"serverUrl":"https://example.invalid","serverTokenFile":"missing","workerId":"test"}`), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "providers.json"), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				if err := run([]string{mode, "--config", file}); err == nil || !strings.Contains(err.Error(), "providers.json") {
					t.Fatalf("invalid selection accepted: %v", err)
				}
			})
		}
	}
}

func TestBothEntrancesRejectUnreadableProviderSelection(t *testing.T) {
	for _, mode := range []string{"check", "run"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			config := filepath.Join(dir, "config.local.json")
			if err := os.WriteFile(config, []byte(`{"serverUrl":"https://example.invalid","serverTokenFile":"missing","workerId":"test"}`), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(dir, "providers.json"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := run([]string{mode, "--config", config}); err == nil || !strings.Contains(err.Error(), "providers.json") {
				t.Fatalf("unreadable selection accepted: %v", err)
			}
		})
	}
}
