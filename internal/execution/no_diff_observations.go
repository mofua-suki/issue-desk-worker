package execution

import "strings"

// Every review observation needs an explicit classification. A missing or
// stale classification is not evidence that an issue is satisfied.
func noDiffReviewNotes(review Review) []string {
	notes := append(append(append([]string{}, review.Findings...), review.Improvements...), review.ResolvableUncertainties...)
	return append(notes, review.Summary)
}

func noDiffObservationProblems(review Review, criteria map[string]string) []string {
	if review.AcceptanceObservations == nil {
		return []string{"レビュー記述の受入条件との関係が未確認です"}
	}
	remaining := map[string]int{}
	notes := noDiffReviewNotes(review)
	if review.CurrentReviewNotes != nil {
		notes = *review.CurrentReviewNotes
	}
	for _, note := range notes {
		if strings.TrimSpace(note) != "" {
			remaining[note]++
		}
	}
	var problems []string
	for _, observation := range review.AcceptanceObservations {
		if remaining[observation.Text] == 0 {
			problems = append(problems, "レビュー記述の分類が不一致です: "+observation.Text)
			continue
		}
		remaining[observation.Text]--
		switch observation.Status {
		case "other":
			if strings.TrimSpace(observation.Criterion) != "" {
				problems = append(problems, "受入条件と無関係な記述の分類が不正です: "+observation.Text)
			}
		case "unmet":
			if _, ok := criteria[observation.Criterion]; !ok || strings.TrimSpace(observation.Criterion) == "" {
				problems = append(problems, "未達の受入条件を特定できません: "+observation.Text)
			} else {
				problems = append(problems, observation.Criterion+": "+observation.Text)
			}
		default:
			problems = append(problems, "レビュー記述の受入条件への影響が未確定です: "+observation.Text)
		}
	}
	for _, note := range notes {
		if remaining[note] > 0 {
			problems = append(problems, "受入条件との関係を分類していないレビュー記述: "+note)
			remaining[note]--
		}
	}
	return problems
}
