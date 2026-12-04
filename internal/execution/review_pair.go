package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"issue-desk-worker/internal/journal"
	"issue-desk-worker/internal/providers"
)

func (e *Executor) callReviewPair(ctx context.Context, d Descriptor, r *journal.Record, prompt string, files []string, patchHash string, retainEvidence bool) (providers.Answer, error) {
	stableInput := prompt
	for i, path := range files {
		stableInput = strings.ReplaceAll(stableInput, path, fmt.Sprintf("<review file %d>", i+1))
	}
	inputHash := digestReview(patchHash + "\n" + stableInput)
	if r.ReviewPair == nil || r.ReviewPair.InputHash != inputHash {
		r.ReviewPair = &journal.ReviewPair{InputHash: inputHash}
	}
	completed := &r.ReviewPair.Completed
	for i, prior := range completed {
		if prior.Provider != "" && hasJSON(prior.Answer) {
			continue
		}
		current := e.Config
		fresh, err := e.operationalConfig(ctx)
		if err != nil {
			return providers.Answer{}, err
		}
		current.Settings = fresh.Settings
		pair, err := current.ReviewProviders(r.Provider)
		if err != nil {
			return providers.Answer{}, err
		}
		d.reviewer = pair[i]
		if i == 1 && d.reviewer == completed[0].Provider {
			d.reviewer = pair[0]
		}
		answer, err := e.callAIWithSettings(ctx, d, r, prompt, true, files, fresh)
		if err != nil {
			return answer, fmt.Errorf("独立レビュー %d/%d (%s): %w", i+1, len(pair), d.reviewer, err)
		}
		var review map[string]json.RawMessage
		if json.Unmarshal(answer.JSON, &review) != nil || review == nil {
			return answer, errors.New("独立レビューの回答を確認できません")
		}
		completed[i] = journal.CompletedReview{Provider: d.reviewer, Answer: answer.JSON}
		if err := e.Store.Save(r); err != nil {
			return providers.Answer{}, err
		}
	}
	raw, err := combineReviews(completed[0].Answer, completed[1].Answer)
	if err != nil {
		return providers.Answer{}, err
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(raw, &result); err != nil {
		return providers.Answer{}, err
	}
	result["reviewProviders"] = encode([2]string{completed[0].Provider, completed[1].Provider})
	if retainEvidence {
		result["independentReviews"] = encode([2]json.RawMessage{completed[0].Answer, completed[1].Answer})
	}
	return providers.Answer{JSON: encode(result)}, nil
}

// Both reviewers see the same inputs and no output from the other review.
// Preserve the existing review format consumed by rework and publication.
func combineReviews(first, second json.RawMessage) (json.RawMessage, error) {
	var a, b map[string]json.RawMessage
	if json.Unmarshal(first, &a) != nil || json.Unmarshal(second, &b) != nil || a == nil || b == nil {
		return nil, errors.New("独立レビューの回答を確認できません")
	}
	if bytes.Equal(first, second) {
		return first, nil
	}
	left, right := currentReview(first), currentReview(second)
	for _, key := range []string{"findings", "findingKinds", "findingSeverities", "findingSpecs",
		"followups", "improvements", "postMergeChecks", "userJudgments", "uncertainties",
		"resolvableUncertainties", "recordOnly", "interrupts", "acceptanceEvidence", "acceptanceUnmet", "acceptanceObservations"} {
		items := field[[]json.RawMessage](a, key)
		added := field[[]json.RawMessage](b, key)
		if len(added) > 0 {
			a[key] = encode(append(items, added...))
		}
	}
	a["previousFindings"] = encode(combinePreviousFindings(left, right))
	a["breaking"] = encode(left.Breaking || right.Breaking)
	a["tooLarge"] = encode(left.TooLarge || right.TooLarge)
	if left.Summary != right.Summary && right.Summary != "" {
		a["summary"] = encode(left.Summary + "\n" + right.Summary)
	}
	for _, review := range []Review{left, right} {
		if review.Decision != "approve" {
			a["decision"] = encode("hold")
			if !review.Approved() && len(review.Findings) == 0 && !review.Breaking && !review.TooLarge &&
				len(review.Uncertainties) == 0 && len(review.UserJudgments) == 0 && len(review.Interrupts) == 0 {
				// A hold without a finding must survive an approval that has minor findings.
				a["uncertainties"] = encode(append(field[[]string](a, "uncertainties"), review.Summary))
			}
		}
	}
	return encode(a), nil
}

func combinePreviousFindings(first, second Review) []previousFindingLink {
	var links []previousFindingLink
	seen := map[int]int{}
	for i, review := range []Review{first, second} {
		for _, link := range review.PreviousFindings {
			if i == 1 && link.Current != nil {
				current := *link.Current + len(first.Findings)
				link.Current = &current
			}
			if index, exists := seen[link.Index]; exists {
				before := links[index].Status
				if before == "resolved" || before != "unresolved" && link.Status == "unresolved" {
					links[index] = link
				}
			} else {
				seen[link.Index] = len(links)
				links = append(links, link)
			}
		}
	}
	return links
}
