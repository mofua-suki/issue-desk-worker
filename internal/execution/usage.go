package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"issue-desk-worker/internal/journal"
	"issue-desk-worker/internal/providers"
	"slices"
	"strings"
	"time"
)

func (e *Executor) recordUsage(r *journal.Record, d Descriptor, settings providers.Settings, step string, answer providers.Answer, sizes ...usageSize) error {
	usage := answer.Usage
	valid := func(value *int64) *int64 {
		if value != nil && *value >= 0 {
			return value
		}
		return nil
	}
	usage.Input, usage.Output, usage.Cached, usage.CacheWrite = valid(usage.Input), valid(usage.Output), valid(usage.Cached), valid(usage.CacheWrite)
	usage.Calls, usage.ContextMaxTokens, usage.ContextTotalTokens = valid(usage.Calls), valid(usage.ContextMaxTokens), valid(usage.ContextTotalTokens)
	row := map[string]any{"at": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "host": e.Config.Host, "source": "worker", "repo": d.Repo, "issue": d.Issue, "kind": "normal", "step": step, "provider": settings.Provider, "model": settings.Model, "effort": settings.Effort, "tier": d.Tier, "attempt": 1, "generation": max(r.Runs-nonGenerationRuns(r), 1), "dispatchGeneration": d.Generation, "leaseEpoch": r.Epoch, "outcome": answer.Outcome, "elapsedMs": answer.Elapsed.Milliseconds(), "inputTokens": usage.Input, "outputTokens": usage.Output, "cacheReadTokens": usage.Cached, "cacheWriteTokens": usage.CacheWrite, "usageMissingReason": nil}
	if step == "実装" {
		if r.ImplementationTurn == nil || r.ImplementationTurn.Generation != d.Generation || r.ImplementationTurn.Epoch != r.Epoch || r.ImplementationTurn.Count < 0 {
			r.ImplementationTurn = &journal.ImplementationTurn{Generation: d.Generation, Epoch: r.Epoch}
		}
		r.ImplementationTurn.Count++
		row["turn"] = r.ImplementationTurn.Count
	}
	addGenerationTrigger(row, d, r, step)
	for _, size := range sizes {
		size.add(row)
	}
	if step == "独立レビュー" {
		if pairs, ok := reviewFindingSeverities(answer.JSON); ok {
			row["reviewFindingSeverities"] = pairs
		}
	}
	row["billing"] = "subscription"
	if answer.APIKeyMode {
		row["billing"] = "api_credit"
	}
	row["costUsd"] = nil
	if settings.Provider == "claude" && providers.ValidCostUSD(usage.CostUSD) {
		row["costUsd"] = *usage.CostUSD
	}
	row["calls"], row["contextMaxTokens"], row["contextTotalTokens"] = usage.Calls, usage.ContextMaxTokens, usage.ContextTotalTokens
	if usage.Input == nil || usage.Output == nil {
		row["usageMissingReason"] = "usage-unavailable"
	}
	if usage.Cached == nil && settings.Provider == "codex" {
		row["usagePartial"] = true
	}
	if d.Kind == "followup" {
		row["kind"] = "followup"
	}
	if row["outcome"] == "" {
		row["outcome"] = "failed"
	}
	if usage.Input != nil && usage.Output != nil {
		input := *usage.Input
		cached := int64(0)
		write := int64(0)
		if usage.Cached != nil {
			cached = *usage.Cached
		}
		if usage.CacheWrite != nil {
			write = *usage.CacheWrite
		}
		if settings.Provider == "codex" {
			input -= cached
			if input < 0 {
				input = 0
			}
		}
		r.WeightedUsage += float64(input) + 0.1*float64(cached) + 1.25*float64(write) + 5*float64(*usage.Output)
	}
	row["rateLimit"] = usageRateLimit(answer.Limits)
	r.Usage = append(r.Usage, encode(row))
	r.Limits = append(r.Limits, limitRows(e.Config.Host, answer.Limits)...)
	return e.Store.Save(r)
}

const maxRateLimitWindows = 20

// usageRateLimit は実行で読めた制限の値を、受付の使用量の行の rateLimit（6項目）に入れる。
// 受付は窓を20件・名前を200文字までに制限する。名前のない値は受付が帰属できないので除く。
// 最上位の項目は最も使用率の高い窓のもので、取れなかった項目は null にする。
// 何も読めなかった実行は欄ごと null にし、受付が「不明」に数える。0にはしない。
// 受付の欄に入らない isUsingOverage は常に null。
func usageRateLimit(readings []providers.LimitReading) map[string]any {
	// 同じ窓の読み取りは後のものが最新なので、窓ごとに最新を確定してから最上位を選ぶ。
	latest := map[string]providers.LimitReading{}
	var order []string
	for _, reading := range readings {
		name := reading.Limit
		if strings.TrimSpace(name) == "" || len(name) > 200 {
			continue
		}
		if _, dup := latest[name]; !dup {
			if len(latest) >= maxRateLimitWindows {
				continue
			}
			order = append(order, name)
		}
		latest[name] = reading
	}
	if len(order) == 0 {
		return nil
	}
	windows := map[string]any{}
	var top *providers.LimitReading
	for _, name := range order {
		reading := latest[name]
		windows[name] = map[string]any{"utilization": reading.Utilization, "resetsAt": reading.ResetsAt}
		if top == nil || reading.Utilization != nil && (top.Utilization == nil || *reading.Utilization > *top.Utilization) {
			picked := reading
			top = &picked
		}
	}
	return map[string]any{"status": top.Status, "type": top.Limit, "utilization": top.Utilization, "resetsAt": top.ResetsAt, "isUsingOverage": nil, "windows": windows}
}

var errUsageRefused = errors.New("使用量の報告が受付に保存されませんでした")

// Each count is bounded before adding, so large responses cannot overflow the sum.
func usageReceipt(body []byte, rows int) (rejected int, valid bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return 0, false
	}
	remaining := rows
	for _, name := range []string{"added", "duplicate", "rejected"} {
		var count *int
		if json.Unmarshal(fields[name], &count) != nil || count == nil || *count < 0 || *count > remaining {
			return 0, false
		}
		remaining -= *count
		if name == "rejected" {
			rejected = *count
		}
	}
	return rejected, remaining == 0
}

func (e *Executor) flushUsage(ctx context.Context, r *journal.Record) error {
	for r.UsageSent < len(r.Usage) {
		end := r.UsageSent + 500
		if end > len(r.Usage) {
			end = len(r.Usage)
		}
		response, err := e.API.Explicit(ctx, "POST", "/api/v1/usage", encode(map[string]any{"usage": r.Usage[r.UsageSent:end], "limits": []any{}}))
		if err != nil {
			return err
		}
		if response.Status < 200 || response.Status >= 300 {
			return fmt.Errorf("%w: HTTP %d", errUsageRefused, response.Status)
		}
		rejected, valid := usageReceipt(response.Body, end-r.UsageSent)
		if !valid {
			return errors.New("使用量報告の応答が不正です")
		}
		if rejected > 0 {
			return fmt.Errorf("%w: 拒否した行 %d", errUsageRefused, rejected)
		}
		r.UsageSent = end
		if err := e.Store.Save(r); err != nil {
			return err
		}
	}
	return e.flushLimits(ctx, r)
}

// usageSize は使用量の行に足す入力の大きさ。受付の使用量の行の検査（issue-desk-intake
// server/internal/usage）が0以上の整数として受け付ける欄だけを書く。負の値は書かない。
type usageSize struct {
	promptBytes, diffFiles, diffLines int
	review                            bool
}

func (s usageSize) add(row map[string]any) {
	if s.promptBytes >= 0 {
		row["promptTotalBytes"] = s.promptBytes
	}
	if s.review && s.diffFiles >= 0 && s.diffLines >= 0 {
		row["reviewDiffFiles"], row["reviewDiffLines"] = s.diffFiles, s.diffLines
	}
}

// reviewFindingSeverities はレビューAIの回答（正規化前）から指摘ごとの種類と重大度の組を作る。
// 受付の手戻り統計が指摘の内訳を集計する。種類・重大度の数が合わない、または受付の検査
// （server/internal/usage）が受け付けない値を含む回答は欄を書かず、統計で「不明」に数えさせる。
func reviewFindingSeverities(raw json.RawMessage) ([]map[string]string, bool) {
	var review struct {
		Kinds      *[]string `json:"findingKinds"`
		Severities *[]string `json:"findingSeverities"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &review) != nil || review.Kinds == nil || review.Severities == nil || len(*review.Kinds) != len(*review.Severities) {
		return nil, false
	}
	pairs := make([]map[string]string, 0, len(*review.Kinds))
	for i, kind := range *review.Kinds {
		severity := (*review.Severities)[i]
		if !slices.Contains(reworkFindingKinds, kind) || severity != "must" && severity != "minor" {
			return nil, false
		}
		pairs = append(pairs, map[string]string{"kind": kind, "severity": severity})
	}
	return pairs, true
}

type reviewDiffSizeKey struct{}

// withReviewDiffSize はレビューで渡す差分のファイル数と変更行数を、呼び出しの使用量の行へ運ぶ。
func withReviewDiffSize(ctx context.Context, paths []string, diff string) context.Context {
	// ファイルの見出し（diff --git から最初の @@ まで）の ---/+++ を除き、ハンクの中の
	// 追加・削除の行だけを数える。中身が "--- " や "+++ " で始まる行も数える。
	lines := 0
	inHunk := false
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
		case strings.HasPrefix(line, "@@"):
			inHunk = true
		case inHunk && (strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")):
			lines++
		}
	}
	return context.WithValue(ctx, reviewDiffSizeKey{}, [2]int{len(paths), lines})
}

func callUsageSize(ctx context.Context, prompt string, review bool) usageSize {
	size := usageSize{promptBytes: len(prompt), diffFiles: -1, diffLines: -1, review: review}
	if value, ok := ctx.Value(reviewDiffSizeKey{}).([2]int); ok && review {
		size.diffFiles, size.diffLines = value[0], value[1]
	}
	return size
}
