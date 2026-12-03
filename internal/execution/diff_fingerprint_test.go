package execution

import (
	"context"
	"regexp"
	"testing"

	"issue-desk-worker/internal/jobspec"
)

// A held change reports its fingerprint with its head, so the intake can keep
// an approval when only the default branch is merged in later.
func TestHeldReportCarriesDiffFingerprintWithHead(t *testing.T) {
	f := newPipeline(t, "sql")
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil || state.Status != "held" {
		t.Fatal(state, err)
	}
	pattern := regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	if !pattern.MatchString(state.DiffFingerprint) || !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(state.DiffOwnHead) || state.HeadSHA == "" {
		t.Fatalf("保留の報告に指紋とheadがありません: %q %q", state.DiffFingerprint, state.HeadSHA)
	}
	if state.DiffFingerprint == "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatal("変更があるのに空差分の指紋を報告しました")
	}
	reported := false
	for _, sent := range f.ReceivedStates {
		if sent.DiffFingerprint == state.DiffFingerprint && sent.DiffOwnHead == state.DiffOwnHead && sent.HeadSHA == state.HeadSHA {
			reported = true
		}
		if (sent.DiffFingerprint != "") != (sent.DiffOwnHead != "") || (sent.DiffOwnHead != "" && (!regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(sent.DiffOwnHead) || sent.HeadSHA == "")) {
			t.Fatalf("headなしで指紋を送りました: %+v", sent)
		}
	}
	if !reported {
		t.Fatal("3項目を含む状態が送信されませんでした")
	}
}

func TestMergedReportOmitsDiffFingerprint(t *testing.T) {
	f := newPipeline(t, "approve")
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil || state.Status != "merged" {
		t.Fatal(state, err)
	}
	if state.DiffFingerprint != "" || state.DiffOwnHead != "" {
		t.Fatalf("マージ後の報告に指紋を付けました: %s", state.DiffFingerprint)
	}
}

func TestCheckpointOmitsFingerprintWhenBaseIsMissing(t *testing.T) {
	f := newPipeline(t, "sql")
	state, err := f.Executor.Execute(context.Background(), f.Job, func(context.Context) error { return nil })
	if err != nil || state.Status != "held" {
		t.Fatal(state, err)
	}
	r, err := f.Executor.Store.Load(f.Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	r.TargetBase = "missing-base"
	before := len(f.ReceivedStates)
	if err := f.Executor.checkpoint(context.Background(), Descriptor{Descriptor: jobspec.Descriptor{ID: f.Job.ID}}, r, "review"); err != nil {
		t.Fatal(err)
	}
	if len(f.ReceivedStates) != before+1 {
		t.Fatal("checkpoint was not sent")
	}
	sent := f.ReceivedStates[before]
	if sent.HeadSHA == "" || sent.DiffFingerprint != "" || sent.DiffOwnHead != "" {
		t.Fatalf("unexpected state: %+v", sent)
	}
}
