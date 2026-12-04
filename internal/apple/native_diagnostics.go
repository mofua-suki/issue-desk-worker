package apple

import (
	"os"
	"strings"
	"unicode/utf16"

	"issue-desk-worker/internal/process"
	"issue-desk-worker/internal/redact"
)

// nativeDiagnostic reserves space for both important failures and recent output.
// The result prefix and exit code also have to fit the intake's 3000 UTF-16 limit.
func (a *Runner) nativeDiagnostic(out process.Result, err error) string {
	clean := func(s string) string {
		for _, path := range []string{a.Bootstrap.ServerTokenFile, a.Config.WorkerTokenFile} {
			if path != "" {
				if token, e := os.ReadFile(path); e == nil {
					if secret := strings.TrimSpace(string(token)); secret != "" {
						s = strings.ReplaceAll(s, secret, "[秘密]")
					}
				}
			}
		}
		return redact.Diagnostic(s)
	}
	streams := []string{clean(out.Out), clean(out.Err)}
	if err != nil {
		streams = append(streams, clean(err.Error()))
	}
	var priority []string
	var tails []string
	for _, stream := range streams {
		var tail []string
		lines := strings.Split(strings.TrimRight(stream, "\n"), "\n")
		selected := make([]bool, len(lines))
		listing := false
		for i, line := range lines {
			marker := strings.Contains(line, "** TEST FAILED **") || strings.Contains(line, "** BUILD FAILED **")
			flutter := strings.Contains(line, "[E]") || strings.Contains(line, "Some tests failed")
			if strings.Contains(line, "Failing tests:") {
				listing = true
			}
			if listing && i > 0 && strings.TrimSpace(line) == "" {
				listing = false
			}
			if flutter || marker || strings.Contains(line, "error:") || (strings.Contains(line, "Test Case '") && strings.Contains(line, "failed")) || listing {
				selected[i] = true
				if (flutter || marker) && i > 0 {
					selected[i-1] = true
				}
				if flutter && i+1 < len(lines) {
					selected[i+1] = true
				}
			}
		}
		for i, line := range lines {
			if line != "" {
				if selected[i] {
					priority = append(priority, line)
				} else {
					tail = append(tail, line)
				}
			}
		}
		if len(tail) > 0 {
			tails = append(tails, strings.Join(tail, "\n"))
		}
	}
	// Reserve space for recent output, then give unused space to priority lines.
	priorityText := strings.Join(priority, "\n")
	budget := 1450
	if priorityText == "" {
		budget = 2900
	}
	var parts []string
	if len(tails) > 0 {
		budget = (budget - len(tails) + 1) / len(tails)
		for _, tail := range tails {
			parts = append(parts, suffixLines(tail, budget))
		}
	}
	t := strings.Join(parts, "\n")
	if priorityText == "" {
		return t
	}
	if t == "" {
		return suffixUnits(priorityText, 2900)
	}
	p := suffixUnits(priorityText, 2900-len(utf16.Encode([]rune(t)))-1)
	return p + "\n" + t
}

func suffixUnits(s string, limit int) string {
	r := []rune(s)
	units := 0
	i := len(r)
	for i > 0 {
		n := len(utf16.Encode(r[i-1 : i]))
		if units+n > limit {
			break
		}
		units += n
		i--
	}
	return string(r[i:])
}

// Prefer whole recent lines, while retaining a suffix when one line is too long.
func suffixLines(s string, limit int) string {
	part := suffixUnits(s, limit)
	if len(part) < len(s) {
		if i := strings.IndexByte(part, '\n'); i >= 0 && i+1 < len(part) {
			return part[i+1:]
		}
	}
	return part
}
