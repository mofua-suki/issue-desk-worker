package execution

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"issue-desk-worker/internal/intake"
	"issue-desk-worker/internal/journal"
	"issue-desk-worker/internal/providers"
)

func TestUsageAfterHoldError(t *testing.T) {
	for _, tc := range []struct {
		name, step                          string
		permission, providerHold, usageFail bool
	}{
		{name: "implementation", step: "実装"},
		{name: "review", step: "独立レビュー", permission: true},
		{name: "conflict", step: "競合解消"},
		{name: "conflict-provider-hold-and-usage-save", step: "競合解消", providerHold: true, usageFail: true},
		{name: "claude-key-retry", step: "実装"},
		{name: "report-completion", step: "実装報告補完", permission: true},
		{name: "host-and-usage-save", step: "実装", usageFail: true},
	} {
		for _, usage := range []struct{ name, missingReason string }{
			{"known", ""}, {"missing", "usage-unavailable"},
		} {
			t.Run(tc.name+"/"+usage.name, func(t *testing.T) {
				e, r, root := fileExecutor(t)
				e.Config.Host, e.Config.RuntimeDir, e.Config.WorkerTokenFile = "fixture", e.Store.Root, filepath.Join(root, "token")
				e.Config.Model = "fixture-model"
				e.settingsSnapshot = &settingsSnapshot{config: e.Config}
				key := strings.Join([]string{"sk", "ant", strings.Repeat("fixture", 4)}, "-")
				writeFixture(t, filepath.Join(root, "claude-api-key"), key)
				token := "idk_" + strings.Repeat("a", 43)
				api, err := intake.New(configBootstrap("https://fixture.invalid"), token, nativeTransport(func(req *http.Request) (*http.Response, error) {
					if req.Method != http.MethodPost || req.URL.Path != "/api/v1/jobs/1/events" || req.Header.Get("Authorization") != "Bearer "+token {
						t.Fatalf("unexpected intake request or authorization: %s %s", req.Method, req.URL.Path)
					}
					return nativeResponse(http.StatusOK, json.RawMessage(`{"job":{"id":1},"usageLimitReason":null}`)), nil
				}))
				if err != nil {
					t.Fatal(err)
				}
				e.API = api
				if err := e.loadHostHolds(); err != nil {
					t.Fatal(err)
				}
				d := Descriptor{conflictResolution: tc.step == "競合解消"}
				d.ID, d.Provider, d.Repo, d.Issue = r.ID, r.Provider, r.Repo, r.Issue
				r.Epoch, r.Runs, r.Session = 3, 1, "implementation-session"
				ctx := t.Context()
				limit := &providers.UsageLimit{Provider: "claude"}
				var callErr error = limit
				if tc.permission {
					callErr = &os.PathError{Op: "open", Path: r.Tree, Err: os.ErrPermission}
				}
				holdPath := e.holdFile()
				journalPath := filepath.Join(e.Store.Root, "state", "job-1.json")
				if tc.providerHold {
					holdPath = journalPath
				}
				blockedPaths := []string{holdPath}
				if tc.usageFail && journalPath != holdPath {
					blockedPaths = append(blockedPaths, journalPath)
				}
				apiKeyRetry := tc.name == "claude-key-retry"
				if apiKeyRetry {
					setClaudeCallHold(t, e, true)
				}
				calls := 0
				input, output := int64(23), int64(7)
				answer := providers.Answer{Transient: tc.permission, APIKeyMode: apiKeyRetry}
				if usage.missingReason == "" {
					answer.Usage = providers.Usage{Input: &input, Output: &output}
				}
				e.transientWait = func(context.Context, time.Duration) error {
					t.Error("retried after a hold save error")
					return errors.New("unexpected retry")
				}
				e.Call = func(_ context.Context, req providers.Request) (providers.Answer, error) {
					calls++
					if apiKeyRetry && (req.APIKey != key || req.Session != r.Session) {
						t.Fatal("retry did not use the key and original session")
					}
					for _, path := range blockedPaths {
						if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
							t.Fatal(err)
						}
						if err := os.Mkdir(path, 0700); err != nil {
							t.Fatal(err)
						}
					}
					return answer, callErr
				}
				switch tc.name {
				case "claude-key-retry":
					request := providers.Request{Settings: providers.Settings{Provider: "claude"}}
					_, err = e.retryClaudeWithAPIKey(ctx, d, r, request, tc.step, providers.Answer{}, limit)
				case "report-completion":
					r.ReportCompletion = &journal.ReportCompletion{Provider: r.Provider, Session: r.Session}
					request, requestErr := e.reportCompletionRequest(ctx, d, r, errors.New("missing assumptions"))
					if requestErr != nil {
						t.Fatal(requestErr)
					}
					_, err = e.callReportCompletion(ctx, d, r, request)
				default:
					_, err = e.callAIOnce(ctx, d, r, "fixture", tc.name == "review", nil)
				}
				var rename, usageRename *os.LinkError
				var quota *providers.UsageLimit
				if calls != 1 || errors.Is(err, callErr) || errors.As(err, &quota) || !errors.As(err, &rename) || rename.New != holdPath {
					t.Fatalf("calls=%d, want hold save failure at %s, got %v", calls, holdPath, err)
				}
				saved := r
				if tc.usageFail {
					joined, ok := err.(interface{ Unwrap() []error })
					if !ok || len(joined.Unwrap()) != 2 || !errors.As(joined.Unwrap()[1], &usageRename) || usageRename == rename || usageRename.New != journalPath {
						t.Fatalf("want separate usage save failure at %s, got %v", journalPath, err)
					}
				} else {
					saved, err = e.Store.Load(r.ID)
					if err != nil || saved == nil {
						t.Fatalf("load usage: record=%v, error=%v", saved, err)
					}
				}
				if len(saved.Usage) != 1 {
					t.Fatalf("want one usage row, got %s", saved.Usage)
				}
				var row struct {
					Repo    string `json:"repo"`
					Issue   int64  `json:"issue"`
					Step    string `json:"step"`
					Input   *int64 `json:"inputTokens"`
					Output  *int64 `json:"outputTokens"`
					Missing string `json:"usageMissingReason"`
				}
				if err := json.Unmarshal(saved.Usage[0], &row); err != nil || row.Repo != d.Repo || row.Issue != d.Issue || row.Step != tc.step {
					t.Fatalf("invalid usage row: %s (%v)", saved.Usage[0], err)
				}
				if !reflect.DeepEqual(row.Input, answer.Usage.Input) || !reflect.DeepEqual(row.Output, answer.Usage.Output) || row.Missing != usage.missingReason {
					t.Fatalf("wrong token counts or missing reason: %s", saved.Usage[0])
				}
			})
		}
	}
}
