package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	intakeapi "issue-desk-worker/internal/intake"
	"issue-desk-worker/internal/webhook"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestSelectedPreflightEntrances exercises the connection file, optional provider
// file, intake configuration, Gitea checks, CLI checks and isolation in order.
func TestSelectedPreflightEntrances(t *testing.T) {
	cases := []struct {
		name, selection, fault string
		codex, claude, agy     bool
		fail                   bool
	}{
		{"omitted", "", "", true, true, false, false},
		{"codex", `["codex"]`, "", true, false, false, false},
		{"claude", `["claude"]`, "", false, true, false, false},
		{"antigravity", `["antigravity"]`, "", false, false, true, false},
		{"multiple", `["claude","antigravity"]`, "", false, true, true, false},
		{"all", `["codex","claude","antigravity"]`, "", true, true, true, false},
		{"version_mismatch", `["antigravity"]`, "version_mismatch", false, false, true, false},
		{"unregistered", `["antigravity"]`, "unregistered", false, false, false, true},
		{"missing", `["antigravity"]`, "missing", false, false, false, true},
		{"bad_version", `["antigravity"]`, "bad_version", false, false, false, true},
		{"version_failure", `["antigravity"]`, "version_failure", false, false, false, true},
		{"auth_failure", `["antigravity"]`, "auth_failure", false, false, false, true},
	}
	for _, mode := range []string{"check", "run"} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				root := t.TempDir()
				log := filepath.Join(root, "calls")
				write := func(name, value string, perm os.FileMode) string {
					t.Helper()
					path := filepath.Join(root, name)
					if err := os.WriteFile(path, []byte(value), perm); err != nil {
						t.Fatal(err)
					}
					return path
				}
				token := write("intake-token", "idk_"+strings.Repeat("a", 43), 0600)
				giteaToken := write("worker-token", "worker-secret", 0600)
				makeCLI := func(name, version, auth string) string {
					script := fmt.Sprintf("#!/bin/sh\necho '%s' \"$1\" >> '%s'\nif [ \"$1\" = --version ]; then %s; elif [ \"$1\" = sandbox ]; then echo ISOLATION_OK; else %s; fi\n", name, log, version, auth)
					return write(name, script, 0700)
				}
				codex := makeCLI("codex", "echo 'codex-cli 0.169.1'", "echo 'Logged in using ChatGPT'")
				claude := makeCLI("claude", "echo '2.1.289 (Claude Code)'", `echo '{"loggedIn":true,"apiProvider":"firstParty","authMethod":"oauth"}'`)
				version, auth := "echo '1.2.9'", "exit 0"
				if tc.fault == "version_mismatch" {
					version = "echo 99.99.99"
				}
				if tc.fault == "bad_version" {
					version = "echo invalid"
				}
				if tc.fault == "version_failure" {
					version = "exit 3"
				}
				if tc.fault == "auth_failure" {
					auth = "exit 4"
				}
				agy := makeCLI("agy", version, auth)
				if tc.fault == "unregistered" {
					agy = ""
				}
				if tc.fault == "missing" {
					agy = filepath.Join(root, "missing")
				}
				gitea := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == "/api/v1/user":
						fmt.Fprint(w, `{"login":"worker"}`)
					case r.Method == "GET" && r.URL.Path == "/api/v1/repos/a/b":
						fmt.Fprint(w, `{}`)
					case r.Method == "PATCH" && strings.HasPrefix(r.URL.Path, "/api/v1/repos/a/b/"):
						w.WriteHeader(http.StatusNotFound)
					default:
						t.Errorf("unexpected Gitea request: %s %s", r.Method, r.URL.Path)
						http.NotFound(w, r)
					}
				}))
				defer gitea.Close()
				fleet := map[string]any{"git": "git", "codex": codex, "claude": claude, "antigravity": map[string]any{"command": agy}, "giteaUrl": gitea.URL, "workerTokenFile": giteaToken, "runtimeDir": root, "assignments": map[string]any{"implementers": map[string]any{"a/b": []string{"test"}}, "workerAccounts": map[string]string{"test": "worker"}}}
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				port := listener.Addr().(*net.TCPAddr).Port
				defer listener.Close()
				fleet["webhook"] = map[string]any{"bind": "127.0.0.1", "port": port}
				heartbeatCh := make(chan map[string]any, 1)
				var acquisitions atomic.Int32
				var failedHeartbeats atomic.Int32
				intake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == "GET" && r.URL.Path == "/api/v1/client-config":
						json.NewEncoder(w).Encode(map[string]any{"version": "v1", "configurationVersion": "c1", "settingsVersion": "s1", "config": fleet})
					case r.Method == "PUT" && r.URL.Path == "/api/v1/hosts/test":
						var status map[string]any
						if err := json.NewDecoder(r.Body).Decode(&status); err != nil {
							t.Error(err)
						}
						if status["ready"] == true {
							select {
							case heartbeatCh <- status:
							default:
							}
							http.Error(w, "stop after heartbeat", http.StatusServiceUnavailable)
						} else if status["ready"] == false {
							failedHeartbeats.Add(1)
							fmt.Fprint(w, `{}`)
						} else {
							t.Errorf("heartbeat ready is missing or invalid: %v", status["ready"])
							http.Error(w, "invalid ready", http.StatusBadRequest)
						}
					default:
						acquisitions.Add(1)
						http.Error(w, "unexpected request", http.StatusInternalServerError)
					}
				}))
				defer intake.Close()
				oldTransport := http.DefaultTransport
				http.DefaultTransport = intake.Client().Transport
				defer func() { http.DefaultTransport = oldTransport }()
				configBytes, err := json.Marshal(map[string]string{"serverUrl": intake.URL, "serverTokenFile": token, "workerId": "test"})
				if err != nil {
					t.Fatal(err)
				}
				config := write("config.local.json", string(configBytes), 0600)
				if tc.selection != "" {
					write("providers.json", tc.selection, 0600)
				}
				stdoutR, stdoutW, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				stderr, err := os.CreateTemp(root, "stderr")
				if err != nil {
					t.Fatal(err)
				}
				oldStdout, oldStderr := os.Stdout, os.Stderr
				os.Stdout, os.Stderr = stdoutW, stderr
				listenCalls := 0
				runErr := runWithController([]string{mode, "--config", config}, func(ctx context.Context, api *intakeapi.Client, host string, selections ...[]string) error {
					return runControllerWithWebhookListen(ctx, api, host, func(_ *webhook.Receiver, cfg webhook.Configuration) error {
						listenCalls++
						if cfg.Port != port || cfg.Bind != "127.0.0.1" {
							t.Errorf("unexpected webhook configuration: %+v", cfg)
						}
						return nil
					}, selections...)
				})
				stdoutW.Close()
				os.Stdout, os.Stderr = oldStdout, oldStderr
				stderr.Close()
				stderrBytes, err := os.ReadFile(stderr.Name())
				if err != nil {
					t.Fatal(err)
				}
				output, err := io.ReadAll(stdoutR)
				stdoutR.Close()
				if err != nil {
					t.Fatal(err)
				}
				var heartbeat map[string]any
				select {
				case heartbeat = <-heartbeatCh:
				default:
				}
				if mode == "run" && !tc.fail && listenCalls != 1 {
					t.Errorf("webhook startup calls = %d, want 1", listenCalls)
				}
				if tc.fail {
					if runErr == nil {
						t.Fatal("failed CLI accepted")
					}
					if mode == "run" && (heartbeat != nil || failedHeartbeats.Load() != 1) {
						t.Fatalf("failed preflight heartbeat: ready=%v, not ready count=%d", heartbeat, failedHeartbeats.Load())
					}
					expected := "版"
					if tc.fault == "unregistered" {
						expected = "AI実行先"
					}
					if tc.fault == "auth_failure" {
						expected = "認証"
					}
					if !strings.Contains(runErr.Error(), expected) || !strings.Contains(strings.ToLower(runErr.Error()), "antigravity") {
						t.Fatalf("wrong failure: %v", runErr)
					}
					if mode == "check" && strings.Contains(string(output), "executionReady") {
						t.Fatalf("reported ready: %s", output)
					}
				} else if mode == "check" {
					if runErr != nil {
						t.Fatal(runErr)
					}
					var result map[string]any
					if err := json.Unmarshal(output, &result); err != nil || result["executionReady"] != true {
						t.Fatalf("check output=%s err=%v", output, err)
					}
				} else if runErr == nil || heartbeat == nil {
					t.Fatalf("run did not send ready heartbeat before server refusal: %v, heartbeat=%v", runErr, heartbeat)
				}
				if tc.fault == "version_mismatch" {
					if mode == "check" && (!strings.Contains(string(stderrBytes), "antigravity:") || (!strings.Contains(string(stderrBytes), "違います") && !strings.Contains(string(stderrBytes), "読めません"))) {
						t.Errorf("check omitted version reason: %s", stderrBytes)
					}
					if mode == "run" {
						rows, ok := heartbeat["cliVersions"].([]any)
						if !ok || len(rows) != 1 {
							t.Fatalf("missing version report: %v", heartbeat)
						}
						row, ok := rows[0].(map[string]any)
						if !ok || row["current"] != "99.99.99" || row["reason"] == nil || row["reason"] == "" {
							t.Errorf("missing version reason: %v", rows)
						} else if row["expected"] != "不明" && !strings.Contains(fmt.Sprint(row["reason"]), "違います") {
							t.Errorf("wrong mismatch reason: %v", row)
						}
					}
				}
				callsBytes, err := os.ReadFile(log)
				if os.IsNotExist(err) {
					callsBytes = nil
				} else if err != nil {
					t.Fatal(err)
				}
				calls := string(callsBytes)
				if !tc.fail {
					for _, c := range []struct {
						call string
						want bool
					}{{"codex login", tc.codex}, {"claude auth", tc.claude}, {"agy -p", tc.agy}, {"codex sandbox", true}} {
						if strings.Contains(calls, c.call) != c.want {
							t.Errorf("%s want %v, calls=%s", c.call, c.want, calls)
						}
					}
				} else if strings.Contains(calls, "codex sandbox") {
					t.Errorf("isolation ran after failed preflight: %s", calls)
				}
				if acquisitions.Load() != 0 {
					t.Errorf("unexpected intake calls: %d", acquisitions.Load())
				}
			})
		}
	}
}
