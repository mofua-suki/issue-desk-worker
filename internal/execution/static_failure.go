package execution

import (
	"encoding/json"
	"regexp"
	"strings"
)

var (
	// Go のコンパイラー・go vet・staticcheck・deadcode の診断は「ファイル.go:行:列: 」で始まる。
	// テストの t.Error・panic のスタックは列を持たないので、この形にならない。
	goToolDiagnostic = regexp.MustCompile(`(?m)^(vet: )?\S+\.go:\d+:\d+: `)
	// go test がテストを動かす前にビルドできなかったパッケージ。[setup failed] は依存の取得の失敗でも出るので含めない。
	goBuildFailed = regexp.MustCompile(`(?m)^FAIL\s+\S+ \[build failed\]\s*$`)
	// 依存・道具の取得の失敗や資源不足で止まった形。静的検査の段でも流し直せば通り得る。
	transientFailure = regexp.MustCompile(`(?im)^killed$|dial tcp|i/o timeout|tls handshake|connection (reset|refused)|econnreset|econnrefused|etimedout|eai_again|enotfound|temporary failure|unexpected eof|signal: killed|out of memory|no space left on device|disk quota exceeded|bad gateway|service unavailable|gateway timeout`)
	// scripts/verify.sh が段ごとに出す終了の行のうち、整形・静的検査・型検査・ビルドの段の不合格。
	// 124以上（timeout・シグナルでの終了）は資源・時間の失敗なので含めない。
	staticStageExit = regexp.MustCompile(`(?mi)^stage=\S*(fmt|format|lint|vet|quality|typecheck|unused|deadcode|staticcheck|build)\S* end=\S+ .*\bexit=([1-9]|[1-9][0-9]|1[01][0-9]|12[0-3])\b`)
)

// failedTestNames は、観測した失敗のうちテスト名の付いたものを返す。
// 観測はメモリ上では map、journal を経ると []any になる。
func failedTestNames(observation map[string]any) []string {
	var failures []struct {
		Test string `json:"test"`
	}
	raw, err := json.Marshal(observation["failures"])
	if err != nil || json.Unmarshal(raw, &failures) != nil {
		return nil
	}
	names := []string{}
	for _, failure := range failures {
		if failure.Test != "" {
			names = append(names, failure.Test)
		}
	}
	return names
}

// staticOrBuildFailure は、不合格がビルド・静的検査の失敗だけで、失敗したテストが無いかを判定する。
// 同じ木で流し直しても結果は変わらないため、再実行せずに修復へ回す。テスト名のある失敗や
// テストの失敗の行（--- FAIL・panic・Node の失敗行）があるとき、取得の失敗や資源不足の形があるときは、
// 流し直すと結果が変わり得るので含めない。
func staticOrBuildFailure(output string, observation map[string]any) bool {
	if len(failedTestNames(observation)) > 0 || transientFailure.MatchString(output) {
		return false
	}
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--- FAIL") || strings.Contains(line, "panic:") || nodeFailureLine(trimmed) {
			return false
		}
	}
	return goToolDiagnostic.MatchString(output) || goBuildFailed.MatchString(output) || staticStageExit.MatchString(output)
}
