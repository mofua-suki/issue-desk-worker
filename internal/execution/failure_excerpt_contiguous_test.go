package execution

import (
	"strings"
	"testing"
)

// 前後の文脈と末尾は、入らない長い行で止め、その先の短い行を拾わない。拾うと、省略記号に挟まれた
// 1行だけの塊（空行・PASS など）で枠を使い、失敗の前後の文脈が減っていた。
func TestFailureExcerptKeepsContextContiguous(t *testing.T) {
	long := strings.Repeat("x", 1500)
	var output strings.Builder
	for i := 0; i < 30; i++ {
		output.WriteString(long + "\nPASS\n")
		if i%6 == 3 {
			output.WriteString("--- FAIL: TestCase" + string(rune('A'+i/6)) + " (0.01s)\n")
		}
	}
	excerpt := failureExcerpt(output.String(), 4000)
	if len([]rune(excerpt)) > 4000 {
		t.Fatalf("excerpt has %d characters", len([]rune(excerpt)))
	}
	for _, name := range []string{"TestCaseA", "TestCaseE"} {
		if !strings.Contains(excerpt, name) {
			t.Fatalf("missing %s: %q", name, excerpt)
		}
	}
	omission := strings.TrimSpace(excerptOmission)
	blocks := strings.Split(excerpt, excerptOmission)
	for k, block := range blocks {
		if k == 0 && block == "" {
			continue // 抜粋が省略記号で始まる
		}
		lines := strings.Split(block, "\n")
		if len(lines) == 1 && !failureMarker(lines[0]) && strings.TrimSpace(lines[0]) != omission {
			t.Fatalf("isolated non-failure line %q in %q", lines[0], excerpt)
		}
	}
}

// 改行で終わらない長い最後の行は飛ばし、その上の要約の行から末尾を入れる。
func TestFailureExcerptSkipsLongLineBeforeContext(t *testing.T) {
	long := strings.Repeat("y", 5000)
	output := strings.Repeat("ok  pkg 0.01s\n", 400) + "--- FAIL: TestX (0.01s)\n    x_test.go:10: before=" + long + "\n    x_test.go:20: second assertion\nℹ tests 3\n" + long
	excerpt := failureExcerpt(output, 2000)
	for _, want := range []string{"--- FAIL: TestX", "x_test.go:20: second assertion", "ℹ tests 3"} {
		if !strings.Contains(excerpt, want) {
			t.Fatalf("missing %q: %q", want, excerpt)
		}
	}
}

func failureMarker(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "--- FAIL")
}
