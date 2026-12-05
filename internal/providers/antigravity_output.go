package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"

	"issue-desk-worker/internal/redact"
	"strings"
)

func antigravityOutput(raw string) map[string]json.RawMessage {
	text := strings.TrimSpace(raw)
	candidates := []string{text}
	lines := strings.Split(text, "\n")
	if len(lines) > 1 {
		candidates = append(candidates, lines[len(lines)-1])
	}
	for _, candidate := range candidates {
		var object map[string]json.RawMessage
		if json.Unmarshal([]byte(candidate), &object) == nil && object != nil {
			return object
		}
		var array []json.RawMessage
		if json.Unmarshal([]byte(candidate), &array) == nil {
			for n := len(array) - 1; n >= 0; n-- {
				if json.Unmarshal(array[n], &object) == nil && object != nil {
					return object
				}
			}
		}
	}
	return nil
}

type antigravitySearchLimitError struct{ key string }

func (e *antigravitySearchLimitError) Error() string {
	return "上限に達したため契約JSONを確定できない"
}

func antigravityResult(ctx context.Context, root map[string]json.RawMessage) (json.RawMessage, error) {
	valid := func(raw []byte) json.RawMessage {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			return nil
		}
		var status string
		_ = json.Unmarshal(obj["status"], &status)
		if status != "completed" && status != "question" && status != "failed" {
			return nil
		}
		keys := []string{"status", "incomplete", "prerequisiteMissing", "summary", "questions", "unverified", "unverifiedKinds", "tests", "followupIssues", "acceptanceTransfers", "selfCheck", "prevention", "assumptions", "similar", "deleteFiles", "addDependencies", "scopeExtensions"}
		out := map[string]json.RawMessage{}
		for _, key := range keys {
			if value, ok := obj[key]; ok {
				out[key] = value
			}
		}
		if _, ok := out["followupIssues"]; !ok {
			out["followupIssues"] = json.RawMessage(`[]`)
		}
		raw, _ = json.Marshal(out)
		if Validate(raw, false) != nil {
			return nil
		}
		return raw
	}
	if raw := valid(root["structured_output"]); raw != nil {
		return raw, nil
	}
	if _, ok := root["summary"]; ok {
		raw, _ := json.Marshal(root)
		if result := valid(raw); result != nil {
			return result, nil
		}
	}
	for _, key := range []string{"result", "response", "text", "output"} {
		raw, ok := root[key]
		if !ok || string(raw) == "null" {
			continue
		}
		var text string
		if json.Unmarshal(raw, &text) != nil {
			continue
		}
		// Record closed objects in closing order, including nested objects.
		type span struct{ start, end int }
		var stack []int
		var spans []span
		inString, escaped := false, false
		for i := 0; i < len(text); i++ {
			c := text[i]
			if inString {
				if escaped {
					escaped = false
				} else if c == '\\' {
					escaped = true
				} else if c == '"' {
					inString = false
				}
				continue
			}
			if c == '"' && len(stack) > 0 {
				inString = true
				continue
			}
			if c == '{' {
				stack = append(stack, i)
			} else if c == '}' && len(stack) > 0 {
				start := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				spans = append(spans, span{start, i + 1})
			}
		}
		// A contract must contain a status key. Index its occurrences once so
		// nested non-contract objects do not consume the decoding budget.
		statusPositions := make([]int, 0)
		var escapePositions []int
		for i := 0; i < len(text); i++ {
			if text[i] == '\\' {
				escapePositions = append(escapePositions, i)
			}
		}
		for pos := 0; pos < len(text); {
			n := strings.Index(text[pos:], `"status"`)
			if n < 0 {
				break
			}
			pos += n
			statusPositions = append(statusPositions, pos)
			pos += len(`"status"`)
		}
		attempts, bytes := 0, 0
		for i := len(spans) - 1; i >= 0; i-- {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			part := spans[i]
			idx := sort.SearchInts(statusPositions, part.start)
			esc := sort.SearchInts(escapePositions, part.start)
			if (idx == len(statusPositions) || statusPositions[idx] >= part.end) && (esc == len(escapePositions) || escapePositions[esc] >= part.end) {
				continue
			}
			size := part.end - part.start
			if attempts >= 256 || size > 8*len(text)-bytes {
				return nil, &antigravitySearchLimitError{key: key}
			}
			attempts++
			bytes += size
			if result := valid([]byte(text[part.start:part.end])); result != nil {
				return result, nil
			}
		}

		continue
	}
	return nil, nil
}

// ErrAntigravityNoAnswer marks an output (status SUCCESS or absent) without a
// structured answer, e.g. print mode ending the turn after soft-denying a command.
var ErrAntigravityNoAnswer = errors.New("Antigravityの構造化回答を確認できません")

var antigravityUnicodeEscape = regexp.MustCompile(`\\u[0-9a-fA-F]{4}`)

func decodeAntigravity(ctx context.Context, raw string, answer *Answer, secrets ...string) (json.RawMessage, error) {
	safe := func(s string) string {
		s = antigravityUnicodeEscape.ReplaceAllStringFunc(s, func(escape string) string {
			decoded, err := strconv.Unquote(`"` + escape + `"`)
			if err != nil {
				return escape
			}
			return decoded
		})
		for _, secret := range secrets {
			s = redact.Secret(s, secret)
		}
		return secretLike.ReplaceAllString(redact.Known(s), redact.Mark)
	}
	root := antigravityOutput(raw)
	if root == nil {
		return nil, fmt.Errorf("応答エラー: AntigravityのJSON応答が不正です: %s", antigravityExcerpt(safe(raw)))
	}
	antigravityMetadata(root, answer)
	keys := make([]string, 0, len(root))
	for key := range root {
		keys = append(keys, safe(key))
	}
	sort.Strings(keys)
	var status string
	if value, ok := root["status"]; ok {
		if json.Unmarshal(value, &status) != nil {
			status = string(value)
		}
		if status != "SUCCESS" {
			return nil, fmt.Errorf("応答エラー: Antigravity status=%s error=%s message=%s keys=%s excerpt=%s", antigravityShort(safe(status), 100), antigravityShort(antigravitySafeValue(root["error"], safe), 150), antigravityShort(antigravitySafeValue(root["message"], safe), 150), antigravityShort(strings.Join(keys, ","), 200), antigravityExcerpt(antigravitySafeCandidate(root, raw, safe)))
		}
	}
	result, searchErr := antigravityResult(ctx, root)
	if searchErr != nil {
		candidate := antigravitySafeCandidate(root, raw, safe)
		if limitErr, ok := searchErr.(*antigravitySearchLimitError); ok {
			var text string
			if json.Unmarshal(root[limitErr.key], &text) == nil {
				candidate = safe(text)
			}
		}
		return nil, fmt.Errorf("応答エラー: Antigravity: %w: keys=%s status=%s excerpt=%s", searchErr, antigravityShort(strings.Join(keys, ","), 200), antigravityShort(safe(status), 100), antigravityExcerpt(candidate))
	}
	if result == nil {

		return nil, fmt.Errorf("応答エラー: %w: keys=%s status=%s excerpt=%s", ErrAntigravityNoAnswer, antigravityShort(strings.Join(keys, ","), 200), antigravityShort(safe(status), 100), antigravityExcerpt(antigravitySafeCandidate(root, raw, safe)))
	}
	return result, nil
}

// Decode JSON strings before sanitizing, including strings inside error objects.
func antigravitySafeValue(raw json.RawMessage, safe func(string) string) string {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return safe(string(raw))
	}
	var clean func(any) any
	clean = func(v any) any {
		switch x := v.(type) {
		case string:
			return safe(x)
		case []any:
			for i := range x {
				x[i] = clean(x[i])
			}
			return x
		case map[string]any:
			m := make(map[string]any, len(x))
			for k, v := range x {
				m[safe(k)] = clean(v)
			}
			return m
		default:
			return v
		}
	}
	b, _ := json.Marshal(clean(value))
	return string(b)
}

func antigravitySafeCandidate(root map[string]json.RawMessage, raw string, safe func(string) string) string {
	candidate := antigravityCandidate(root, raw)
	if candidate == raw {
		return antigravitySafeValue(json.RawMessage(raw), safe)
	}
	return safe(candidate)
}

func antigravityCandidate(root map[string]json.RawMessage, raw string) string {
	for _, key := range []string{"result", "response", "text", "output"} {
		var value string
		if rawValue, ok := root[key]; ok && string(rawValue) != "null" && json.Unmarshal(rawValue, &value) == nil {
			return value
		}
	}
	return raw
}

func antigravityShort(s string, limit int) string {
	r := []rune(s)
	if len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return s
}

func antigravityExcerpt(s string) string {
	r := []rune(s)
	if len(r) <= 1000 {
		return s
	}
	return string(r[:500]) + " … " + string(r[len(r)-500:])
}

func antigravityMetadata(root map[string]json.RawMessage, answer *Answer) {
	for _, key := range []string{"conversation_id", "conversationId", "conversation", "session_id", "sessionId"} {
		if value, ok := root[key]; ok && string(value) != "null" {
			var s string
			if json.Unmarshal(value, &s) == nil && sessionPattern.MatchString(s) {
				answer.Session = s
			}
			break
		}
	}
	for _, key := range []string{"usage", "usageMetadata"} {
		if value, ok := root[key]; ok && string(value) != "null" {
			answer.Usage = readUsage(value, "antigravity")
			break
		}
	}
	answer.Usage.Calls = nonnegativeInt(root["num_turns"])

	for _, key := range []string{"denied_actions", "deniedActions"} {
		if raw, ok := root[key]; ok && string(raw) != "null" {
			_ = json.Unmarshal(raw, &answer.Denied)
			break
		}
	}
}
