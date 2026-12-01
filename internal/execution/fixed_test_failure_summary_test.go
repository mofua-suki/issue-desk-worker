package execution

import (
	"strings"
	"testing"
)

// 再実行で合格した回の1回目の要点（firstFailure）は、失敗の抜粋の先頭ではなく失敗の行から作る。
// Go と Node が同じ出力に混ざると失敗したテスト名を観測できず、抜粋の先頭（省略記号と PASS の行）が
// 要点になっていた。
func TestFixedTestFailureSummaryUsesFailureLines(t *testing.T) {
	var output strings.Builder
	for i := 0; i < 400; i++ {
		output.WriteString("--- PASS: TestAIClassifierRejectsUnsupportedAndAmbiguousAssignments (0.00s)\n\nPASS\n")
		if i == 200 {
			output.WriteString("--- FAIL: TestReceiptArchivedRejected/replay (0.23s)\n    archive_test.go:585: before != after\n")
			output.WriteString("FAIL\tissue-desk-intake/server/internal/consultations\t165.0s\n")
		}
	}
	output.WriteString("✖ 整形が必要です (12ms)\nℹ fail 1\n")
	detail := failureExcerpt(output.String(), 4000)
	summary := fixedTestFailureSummary(TestResult{Detail: detail})
	// パッケージの FAIL 行は、テスト名の --- FAIL があるので省く。
	want := "--- FAIL: TestReceiptArchivedRejected/replay (0.23s); ✖ 整形が必要です (12ms); ℹ fail 1"
	if summary != want {
		t.Fatalf("summary=%q\nwant=%q", summary, want)
	}
	// 目印が無いときは、省略記号と空行を除いた本文を先頭から使う。
	if got := fixedTestFailureSummary(TestResult{Detail: excerptOmission + "\nerror TS2304: Cannot find name 'x'.\n\nELIFECYCLE Command failed.\n"}); got != "error TS2304: Cannot find name 'x'.\nELIFECYCLE Command failed." {
		t.Fatalf("without markers summary=%q", got)
	}
	if got := fixedTestFailureSummary(TestResult{Detail: "lib/a.dart:1:2: Error: Undefined name 'x'.\nSome tests failed.\n"}); got != "lib/a.dart:1:2: Error: Undefined name 'x'." {
		t.Fatalf("dart summary=%q", got)
	}
	if got := fixedTestFailureSummary(TestResult{Detail: excerptOmission}); got != "不合格" {
		t.Fatalf("omission only summary=%q", got)
	}
}
