package execution

import (
	"encoding/json"
	"maps"
	"strings"
)

// 待機原因を最終報告の直下へ複製するときの上限。受付は result を32768単位までしか受け付けず、
// 直下の欄は実装報告（implementationResult）のように省けないため、ここで収める。
const (
	waitCauseItemUnits   = 300
	waitCauseReasonUnits = 600
	waitCauseItems       = 10
)

// clipUnits は JSON に符号化したときの長さが n 以内になるよう文字列を切る。
func clipUnits(s string, n int) string {
	units := 0
	for i, r := range s {
		units += resultUnits(string(r)) - 2
		if units > n {
			return s[:i]
		}
	}
	return s
}

// clipWaitCause keeps a nonblank fragment from the recorded cause when a
// leading rune cannot fit in the available JSON units.
func clipWaitCause(text string, units int) string {
	text = strings.TrimSpace(text)
	if prefix := clipUnits(text, units); prefix != "" {
		return prefix
	}
	for _, r := range text {
		fragment := string(r)
		if strings.TrimSpace(fragment) != "" && resultUnits(fragment)-2 <= units {
			return fragment
		}
	}
	return ""
}

func clipQuestions(questions []string) []string {
	if len(questions) > waitCauseItems {
		questions = questions[:waitCauseItems]
	}
	out := make([]string, 0, len(questions))
	for _, q := range questions {
		if text := clipWaitCause(q, waitCauseItemUnits); text != "" {
			out = append(out, text)
		}
	}
	return out
}

func clipTextList(value any, redact func(string) string) any {
	list, ok := value.([]any)
	if !ok {
		return nil
	}
	out := []any{}
	for _, item := range list {
		if text, ok := item.(string); ok && len(out) < waitCauseItems {
			out = append(out, clipUnits(redact(text), waitCauseItemUnits))
		}
	}
	return out
}

// shrinkWaitCause は、省ける報告を省いても result が受付の上限を超えるとき、
// 直下の questions と incomplete を段階的に縮めて残り容量に収める。fits が真になった時点で止める。
func shrinkWaitCause(result map[string]any, fits func() bool, apply func()) {
	questions, _ := result["questions"].([]any)
	incomplete, _ := result["incomplete"].(map[string]any)
	if len(questions) == 0 && incomplete == nil {
		return
	}
	for _, step := range []struct{ units, items, reasonUnits int }{{150, 10, 300}, {60, 5, 120}, {30, 3, 60}, {15, 1, 30}, {5, 1, 10}, {4, 1, 4}, {3, 1, 3}, {2, 1, 2}, {1, 1, 1}} {
		shortened := clipAnyList(questions, step.units, step.items)
		if len(questions) > 0 && len(shortened) == 0 {
			continue
		}
		reduced := maps.Clone(incomplete)
		if reason, ok := incomplete["reason"].(string); ok {
			clipped := clipWaitCause(reason, step.reasonUnits)
			if clipped == "" && strings.TrimSpace(reason) != "" {
				continue
			}
			reduced["reason"] = clipped
		}
		for _, key := range []string{"completed", "remaining"} {
			if list, ok := incomplete[key].([]any); ok {
				reduced[key] = clipAnyList(list, step.units, step.items)
			}
		}
		if len(questions) > 0 {
			result["questions"] = shortened
		}
		if incomplete != nil {
			result["incomplete"] = reduced
		}
		apply()
		if fits() {
			return
		}
	}
}

func clipAnyList(list []any, units, items int) []any {
	out := []any{}
	for _, item := range list {
		if text, ok := item.(string); ok && len(out) < items {
			if clipped := clipWaitCause(text, units); clipped != "" {
				out = append(out, clipped)
			}
		}
	}
	return out
}

// clipIncomplete は incomplete の既存欄（reason・completed・remaining・blocked）だけを上限内にして残す。
func clipIncomplete(raw json.RawMessage, redact func(string) string) json.RawMessage {
	var in map[string]any
	if json.Unmarshal(raw, &in) != nil {
		return nil
	}
	out := map[string]any{}
	if reason, ok := in["reason"].(string); ok {
		out["reason"] = clipUnits(redact(reason), waitCauseReasonUnits)
	}
	for _, key := range []string{"completed", "remaining"} {
		out[key] = clipTextList(in[key], redact)
	}
	if blocked, ok := in["blocked"].(bool); ok {
		out["blocked"] = blocked
	} else {
		out["blocked"] = nil
	}
	return encode(out)
}
