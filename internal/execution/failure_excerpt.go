package execution

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const excerptOmission = "\n... (省略) ...\n"

var dartDiagnostic = regexp.MustCompile(`\S+:[0-9]+:[0-9]+: Error:`)

// failureExcerpt redacts before selecting diagnostics. Limits count Unicode characters.
func failureExcerpt(output string, limit int) string {
	output = redactKnown(output)
	if limit <= 0 {
		return ""
	}
	runes := []rune(output)
	if len(runes) <= limit {
		return output
	}
	lines := strings.Split(output, "\n")
	selected := make([]bool, len(lines))
	var diagnostics []int
	var failures []int
	firstDart := -1
	for i, line := range lines {
		if firstDart < 0 && dartDiagnostic.MatchString(line) {
			firstDart = i
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "eperm") || strings.Contains(lower, "eacces") || strings.Contains(lower, "permission denied") || strings.Contains(line, "作業ツリー外のアクセス権限") {
			diagnostics = append(diagnostics, i)
		} else if failureMarkerLine(line) {
			failures = append(failures, i)
		}
	}
	if firstDart >= 0 {
		diagnostics = append([]int{firstDart}, diagnostics...)
	}
	markers := append(diagnostics, failures...)
	omission := []rune(excerptOmission)
	if len(markers) == 0 {
		if limit <= len(omission) {
			return string(runes[len(runes)-limit:])
		}
		return excerptOmission + string(runes[len(runes)-(limit-len(omission)):])
	}
	if limit <= len(omission) {
		return string([]rune(lines[markers[0]])[:min(limit, len([]rune(lines[markers[0]])))])
	}
	budget := limit
	chosen := make([]string, len(lines))
	var positions []int
	timeoutTests := make([]bool, len(lines))
	for i := 0; i+1 < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "panic: test timed out") && strings.TrimSpace(lines[i+1]) == "running tests:" {
			for j := i + 2; j < len(lines) && strings.TrimSpace(lines[j]) != "" && (lines[j][0] == ' ' || lines[j][0] == '\t'); j++ {
				timeoutTests[j] = true
			}
		}
	}
	// add は行を選び、入れられなかったら false を返す（既に選んだ行は true）。
	add := func(i int, capLine bool) bool {
		if i < 0 || i >= len(lines) {
			return false
		}
		if selected[i] {
			return true
		}
		position := sort.SearchInts(positions, i)
		prev, next := -1, len(lines)
		if position > 0 {
			prev = positions[position-1]
		}
		if position < len(positions) {
			next = positions[position]
		}
		// Replace the old gap with the actual separators around this line.
		separator := func(left, right int) int {
			if left < 0 && right == len(lines) {
				return 0
			}
			if right == left+1 {
				if left < 0 || right == len(lines) {
					return 0
				}
				return 1
			}
			return len(omission)
		}
		overhead := separator(prev, i) + separator(i, next) - separator(prev, next)
		line := []rune(lines[i])
		available := budget - overhead
		if available <= 0 {
			return false
		}
		if capLine && available > limit/3 && limit/3 > 0 {
			available = limit / 3
		}
		if len(line) > available {
			if !capLine || timeoutTests[i] {
				return false
			}
			line = line[:available]
		}
		chosen[i] = string(line)
		selected[i] = true
		positions = append(positions, 0)
		copy(positions[position+1:], positions[position:])
		positions[position] = i
		budget -= len(line) + overhead
		return true
	}
	// Reserve space for the first diagnostic before selecting timeout information.
	if len(diagnostics) > 0 {
		add(diagnostics[0], true)
	}
	// A Go timeout lists running tests immediately after its panic line.
	for i := 0; i+1 < len(lines); i++ {
		if !strings.HasPrefix(strings.TrimSpace(lines[i]), "panic: test timed out") || strings.TrimSpace(lines[i+1]) != "running tests:" {
			continue
		}
		add(i, true)
		add(i+1, true)
		for j := i + 2; j < len(lines); j++ {
			line := lines[j]
			if strings.TrimSpace(line) == "" || (line[0] != ' ' && line[0] != '\t') {
				break
			}
			add(j, false)
		}
	}
	for _, i := range diagnostics {
		add(i, true)
	}
	for _, i := range markers {
		add(i, true)
	}
	// 前後の文脈は、入らない行で止める。飛ばして先の短い行を拾うと、省略記号に挟まれた孤立した行
	// （空行・PASS など）で枠を使い、失敗の前後の文脈が減るため。
	before := make([]bool, len(markers))
	after := make([]bool, len(markers))
	for distance := 1; distance <= 12; distance++ {
		for k, i := range markers {
			if !before[k] && !add(i-distance, false) {
				before[k] = true
			}
			if !after[k] && !add(i+distance, false) {
				after[k] = true
			}
		}
	}
	// 末尾も、1行入れた後は入らない行で止める。改行で終わらない長い最後の行は飛ばし、その上の要約の
	// 行から入れる。
	started := false
	for i := len(lines) - 1; i >= 0; i-- {
		if add(i, false) {
			started = true
		} else if started {
			break
		}
	}
	var b strings.Builder
	previous := -1
	for i, line := range chosen {
		if !selected[i] {
			continue
		}
		if i > previous+1 {
			b.WriteString(excerptOmission)
		} else if previous >= 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
		previous = i
	}
	if previous < len(lines)-1 {
		b.WriteString(excerptOmission)
	}
	return b.String()
}

// failureMarkerLine は、Go・Node のテストの失敗を示す行かを返す。抜粋と再実行の記録の要点で同じ目印を使う。
func failureMarkerLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "--- FAIL") || strings.HasPrefix(trimmed, "FAIL") || strings.Contains(line, "panic:") || nodeFailureLine(trimmed)
}

func nodeFailureLine(line string) bool {
	if strings.HasPrefix(line, "not ok ") || strings.HasPrefix(line, "✖") || strings.Contains(line, "AssertionError") {
		return true
	}
	if strings.HasPrefix(line, "ℹ fail ") {
		count, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "ℹ fail ")))
		return err == nil && count != 0
	}
	return false
}

func fixedTestMessage(prefix, detail string, limit int, hasReason bool) string {
	remaining := limit - len([]rune(prefix))
	if remaining <= 0 {
		return clip(prefix, limit)
	}
	if hasReason {
		reason, output, found := strings.Cut(detail, "\n")
		if found {
			reason = redactKnown(reason) + "\n"
			if len([]rune(reason)) >= remaining {
				return prefix + clip(reason, remaining)
			}
			return prefix + reason + failureExcerpt(output, remaining-len([]rune(reason)))
		}
	}
	return prefix + failureExcerpt(detail, remaining)
}
