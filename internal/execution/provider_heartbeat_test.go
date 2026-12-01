package execution

import (
	"context"
	"encoding/json"
	"issue-desk-worker/internal/config"
	"issue-desk-worker/internal/fleetconfig"
	"issue-desk-worker/internal/intake"
	workerruntime "issue-desk-worker/internal/runtime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestProviderHeartbeatAfterPreflight(t *testing.T) {
	for _, tc := range []struct {
		name, selection string
		want            []string
		fail            bool
	}{
		{"claude", `["claude"]`, []string{"claude"}, false},
		{"antigravity", `["antigravity"]`, []string{"antigravity"}, false},
		{"multiple", `["claude","codex"]`, []string{"codex", "claude"}, false},
		{"no selection file", "", []string{"codex", "claude", "antigravity"}, false},
		{"failed selected preflight", `["claude"]`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			token := filepath.Join(root, "token")
			if err := os.WriteFile(token, []byte("worker-secret"), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.selection != "" {
				if err := os.WriteFile(filepath.Join(root, "providers.json"), []byte(tc.selection), 0600); err != nil {
					t.Fatal(err)
				}
			}
			selected, err := fleetconfig.LoadSelectedProviders(filepath.Join(root, "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			cli := func(name, version, auth string) string {
				path := filepath.Join(root, name)
				script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo '" + version + "'; else echo '" + auth + "'; fi\n"
				if err := os.WriteFile(path, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				return path
			}
			codex := cli("codex", "codex-cli 0.169.1", "Logged in using ChatGPT")
			auth := `{"loggedIn":true,"apiProvider":"firstParty","authMethod":"oauth"}`
			if tc.fail {
				auth = `{"loggedIn":false}`
			}
			claude := cli("claude", "2.1.289 (Claude Code)", auth)
			agy := cli("agy", "1.2.9", "ok")
			gitea := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1/user":
					_, _ = w.Write([]byte(`{"login":"worker"}`))
				case r.URL.Path == "/api/v1/repos/a/b" && r.Method == "GET":
					_, _ = w.Write([]byte(`{}`))
				case r.Method == "PATCH":
					w.WriteHeader(404)
				default:
					http.NotFound(w, r)
				}
			}))
			defer gitea.Close()
			cfg := Configuration{Host: "test", SelectedProviders: selected}
			cfg.RuntimeDir = root
			cfg.WorkerTokenFile = token
			cfg.Codex = codex
			cfg.Claude = claude
			cfg.GiteaURL = gitea.URL
			cfg.Antigravity = &struct {
				Command      string `json:"command"`
				SettingsFile string `json:"settingsFile"`
				Model        string `json:"model"`
			}{Command: agy}
			cfg.Assignments.Implementers = map[string][]string{"a/b": {"test"}}
			cfg.Assignments.WorkerAccounts = map[string]string{"test": "worker"}
			received := make(chan intake.HostStatus, 4)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/client-config":
					_, _ = w.Write([]byte(`{"version":"v","configurationVersion":"c","settingsVersion":"s","config":{}}`))
				case "/api/v1/hosts/test":
					var status intake.HostStatus
					if err := json.NewDecoder(r.Body).Decode(&status); err != nil {
						t.Error(err)
					}
					received <- status
					_, _ = w.Write([]byte(`{}`))
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()
			api, err := intake.New(config.Bootstrap{ServerURL: server.URL, ServerTokenFile: "test", WorkerID: "test"}, "idk_"+strings.Repeat("a", 43), server.Client().Transport)
			if err != nil {
				t.Fatal(err)
			}
			e, err := New(context.Background(), cfg, api)
			if tc.fail {
				if err == nil || e != nil {
					t.Fatal("failed preflight allowed startup")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			runner := workerruntime.Runner{API: api, Executor: e, Status: e.HeartbeatStatus, Capabilities: e.Capabilities(), Capacity: 1, PollInterval: time.Hour, HeartbeatInterval: time.Hour}
			go func() { done <- runner.Run(ctx) }()
			select {
			case status := <-received:
				var got []string
				raw, err := json.Marshal(status.Capabilities["providers"])
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				if !status.Ready || !reflect.DeepEqual(got, tc.want) {
					t.Errorf("ready=%v providers=%v want=%v", status.Ready, got, tc.want)
				}
			case err := <-done:
				t.Fatalf("runner stopped before heartbeat: %v", err)
			case <-time.After(10 * time.Second):
				t.Error("heartbeat was not sent")
			}
			cancel()
			<-done
		})
	}
}
