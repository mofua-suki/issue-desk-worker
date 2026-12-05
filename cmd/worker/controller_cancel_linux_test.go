package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"issue-desk-worker/internal/config"
	"issue-desk-worker/internal/intake"
	"issue-desk-worker/internal/requeststore"
	"issue-desk-worker/internal/webhook"
)

type cancellationTransport func(*http.Request) (*http.Response, error)

func (f cancellationTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLinuxControllerRecoversMergeCancellation(t *testing.T) {
	t.Run("without repo slots", func(t *testing.T) { testLinuxControllerMergeCancellation(t, false) })
	t.Run("with assigned repo", func(t *testing.T) { testLinuxControllerMergeCancellation(t, true) })
}

func testLinuxControllerMergeCancellation(t *testing.T, assigned bool) {
	t.Helper()
	const host, repo = "test", "owner/old"
	const assignedRepo = "owner/preflight"
	const brokenID, requestID, probeID = "100-aabbccdd", "101-aabbccdd", "102-aabbccdd"
	root := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	token := write("token", "fixture-worker-token", 0600)
	codex := write("codex", `#!/bin/sh
case "$1" in
  --version) echo 'codex-cli 0.169.1';;
  login) echo 'Logged in using ChatGPT';;
  sandbox) echo ISOLATION_OK;;
  *) exit 1;;
esac
`, 0700)
	store := requeststore.Under(root)
	request := requeststore.Request{ID: requestID, Kind: "merge_manual", Repo: repo, Payload: json.RawMessage(`{"number":1,"head":"1111111111111111111111111111111111111111"}`)}
	if err := store.Save(&requeststore.Progress{Request: request, Stage: "claimed"}); err != nil {
		t.Fatal(err)
	}
	probe := request
	probe.ID = probeID
	if err := store.Save(&requeststore.Progress{Request: probe, Stage: "claimed"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.File(brokenID), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	gitea := func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/user":
			fmt.Fprint(w, `{"login":"worker"}`)
		case "GET /api/v1/repos/owner/preflight":
			fmt.Fprint(w, `{}`)
		case "PATCH /api/v1/repos/owner/preflight/issues/0", "PATCH /api/v1/repos/owner/preflight/pulls/0":
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected Gitea request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}
	repositories := []map[string]any{{"name": repo, "testCommand": []string{"unexpected-full-test"}}}
	if assigned {
		repositories = append(repositories, map[string]any{"name": assignedRepo, "testCommand": []string{"unexpected-full-test"}})
	}
	fleet := map[string]any{
		"git": "git", "codex": codex, "giteaUrl": "https://gitea.example", "workerTokenFile": token, "runtimeDir": root,
		"assignments":  map[string]any{"implementers": map[string][]string{assignedRepo: {host}}, "workerAccounts": map[string]string{host: "worker"}, "pollSeconds": 1},
		"repositories": repositories,
		"webhook":      map[string]any{"bind": "127.0.0.1", "port": 18080},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	route := "/api/v1/requests/"
	var gets, posts, polls, ready, mergePolls atomic.Int32
	serveIntake := func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/client-config":
			json.NewEncoder(w).Encode(map[string]any{"version": "v1", "configurationVersion": "c1", "settingsVersion": "s1", "config": fleet})
		case "PUT /api/v1/hosts/" + host:
			var status intake.HostStatus
			if err := json.NewDecoder(r.Body).Decode(&status); err != nil {
				t.Error(err)
			}
			if status.Ready {
				ready.Add(1)
			}
			fmt.Fprint(w, `{}`)
		case "GET /api/v1/commands":
			fmt.Fprint(w, `{"commands":[]}`)
		case "GET " + route + "next":
			if !assigned || r.URL.Query().Get("repo") != assignedRepo {
				t.Errorf("unexpected request poll: %s", r.URL)
			}
			if r.URL.Query().Get("kind") == "merge_manual" {
				mergePolls.Add(1)
			}
			fmt.Fprint(w, `{"request":null}`)
		case "POST /api/v1/jobs/next":
			if !assigned {
				t.Error("unexpected job poll without assigned repositories")
			}
			fmt.Fprint(w, `{"job":null}`)
			cancel()
		case "GET " + route + requestID:
			gets.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"request": struct {
				requeststore.Request
				Status            string `json:"status"`
				ClaimedBy         string `json:"claimedBy"`
				CancelRequestedAt string `json:"cancelRequestedAt"`
			}{request, "claimed", host, "2026-12-05T00:00:00Z"}})
		case "POST " + route + requestID + "/result":
			posts.Add(1)
			var body struct {
				Result struct{ Status string }
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Result.Status != "cancelled" {
				t.Errorf("cancelled result: %+v, err=%v", body, err)
			}
			w.WriteHeader(http.StatusNoContent)
		case "GET " + route + probeID:
			w.WriteHeader(http.StatusNotFound)
			if polls.Add(1) == 2 && !assigned {
				cancel()
			}
		default:
			t.Errorf("unexpected intake request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}
	transport := cancellationTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch r.URL.Host {
		case "intake.example":
			serveIntake(w, r)
		case "gitea.example":
			gitea(w, r)
		default:
			t.Errorf("unexpected HTTP host: %s", r.URL.Host)
			http.NotFound(w, r)
		}
		return w.Result(), nil
	})
	oldTransport := http.DefaultTransport
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = oldTransport }()

	api, err := intake.New(config.Bootstrap{ServerURL: "https://intake.example", WorkerID: host, ServerTokenFile: token}, "idk_"+strings.Repeat("a", 43), transport)
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := os.CreateTemp(root, "maintenance-log")
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = stderr
	defer func() { os.Stderr = oldStderr; stderr.Close() }()
	runErr := runControllerWithWebhookListen(ctx, api, host, func(*webhook.Receiver, webhook.Configuration) error { return nil }, []string{"codex"})
	var wantCycles, wantMergePolls int32 = 2, 0
	if assigned {
		wantCycles, wantMergePolls = 1, 1
	}
	if !errors.Is(runErr, context.Canceled) || ready.Load() < 1 || gets.Load() != 1 || posts.Load() != 1 || polls.Load() != wantCycles || mergePolls.Load() != wantMergePolls {
		t.Fatalf("run=%v ready=%d GET=%d POST=%d cycles=%d merge polls=%d", runErr, ready.Load(), gets.Load(), posts.Load(), polls.Load(), mergePolls.Load())
	}
	log, err := os.ReadFile(stderr.Name())
	if err != nil || !strings.Contains(string(log), "依頼確認を完了できませんでした: 依頼"+brokenID) {
		t.Fatalf("maintenance error did not reach controller log: %s, err=%v", log, err)
	}
	saved, err := store.Saved(requestID)
	if err != nil || saved.Stage != "result" || !strings.Contains(string(saved.Result), `"status":"cancelled"`) {
		t.Fatalf("saved cancellation: %+v, err=%v", saved, err)
	}
}
