package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"issue-desk-worker/internal/intake"
)

type diagnosticError struct {
	cause       error
	stage, safe string
}

func (e diagnosticError) Error() string               { return e.cause.Error() }
func (e diagnosticError) Unwrap() error               { return e.cause }
func (e diagnosticError) ExecutionStage() string      { return e.stage }
func (e diagnosticError) SafeExecutionReason() string { return e.safe }

func TestUnclassifiedExecutionErrorDetail(t *testing.T) {
	err := diagnosticError{cause: errors.New("https://user:password@example.invalid token=secret"), stage: "implement", safe: "実行に失敗しました: https://example.invalid token=[REDACTED]"}
	detail := executionErrorDetail(err)
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	logExecutionError(1, detail)
	if detail["kind"] != "execution_error" || detail["stage"] != "implement" || detail["reason"] != err.safe || !strings.Contains(logs.String(), `stage="implement"`) || !strings.Contains(logs.String(), "execution_reason=") || strings.Contains(logs.String(), "password") || strings.Contains(logs.String(), "secret") || strings.Contains(detail["reason"], "password") || strings.Contains(detail["reason"], "secret") {
		t.Fatalf("detail=%v log=%q", detail, logs.String())
	}
	temporary := diagnosticError{cause: &intake.TransportError{}, stage: "implement", safe: "安全な理由"}
	if got := executionErrorDetail(temporary)["kind"]; got != "transport_failure" {
		t.Fatalf("temporary kind=%q", got)
	}
	now := time.Now()
	a := assignment(now)
	renewal, marshalErr := json.Marshal(a)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	var reported intake.State
	api := leaseClient(t, func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/lease") {
			return leaseResponse(200, string(renewal))
		}
		if strings.HasSuffix(req.URL.Path, "/state") {
			if decodeErr := json.NewDecoder(req.Body).Decode(&reported); decodeErr != nil {
				t.Error(decodeErr)
			}
			return leaseResponse(204, "")
		}
		t.Errorf("unexpected request: %s", req.URL.Path)
		return leaseResponse(400, "")
	})
	runner := Runner{API: api, Executor: fakeExecutor{fn: func(context.Context, func(context.Context) error) (intake.State, error) { return intake.State{}, err }}, RenewInterval: time.Hour, Now: func() time.Time { return now }}
	logs.Reset()
	if runErr := runner.execute(context.Background(), a); runErr == nil {
		t.Fatal("execution failure was lost")
	}
	var view struct {
		Error map[string]string `json:"lastExecutionError"`
	}
	if json.Unmarshal(reported.View, &view) != nil || reported.Status != "running" || view.Error["stage"] != "implement" || view.Error["reason"] != err.safe || strings.Contains(string(reported.View), "password") || strings.Contains(string(reported.View), "secret") || !strings.Contains(logs.String(), `stage="implement"`) || !strings.Contains(logs.String(), "execution_reason=") || strings.Contains(logs.String(), "password") || strings.Contains(logs.String(), "secret") {
		t.Fatalf("reported=%+v", reported)
	}
}
