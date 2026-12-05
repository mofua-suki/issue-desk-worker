package execution

import "encoding/json"

const (
	questionHoldCauseAIQuestion         = "ai_question"
	questionHoldCausePrerequisite       = "prerequisite"
	questionHoldCauseAIIncomplete       = "ai_incomplete"
	questionHoldCauseRunLimit           = "run_limit"
	questionHoldCauseUsageLimit         = "usage_limit"
	questionHoldCauseEnvironment        = "environment"
	questionHoldCauseProviderUnassigned = "provider_unassigned"
	questionHoldCauseOther              = "other"
)

func isQuestionHoldReason(reason string) bool {
	return reason == "question" || reason == "prerequisite_missing"
}

// questionHoldCause classifies why a job stopped with holdReason question or
// prerequisite_missing, without overwriting a cause the caller already set.
func questionHoldCause(reason string, view map[string]any, result json.RawMessage) string {
	if existing, ok := view["questionHoldCause"].(string); ok && existing != "" {
		return existing
	}
	if reason == "prerequisite_missing" {
		return questionHoldCausePrerequisite
	}
	if viewHasCauseFlag(view, "implementationRunLimit") {
		return questionHoldCauseRunLimit
	}
	if viewHasCauseFlag(view, "implementationUsageStop") {
		return questionHoldCauseUsageLimit
	}
	if viewHasCauseFlag(view, "environment") {
		return questionHoldCauseEnvironment
	}
	var implementation Implementation
	if hasJSON(result) && json.Unmarshal(result, &implementation) == nil {
		if implementation.Status == "question" || len(implementation.Questions) > 0 {
			return questionHoldCauseAIQuestion
		}
		if implementation.Status != "" && implementation.Status != "completed" {
			if hasJSON(implementation.PrerequisiteMissing) {
				return questionHoldCausePrerequisite
			}
			return questionHoldCauseAIIncomplete
		}
	}
	return questionHoldCauseOther
}

func viewHasCauseFlag(view map[string]any, key string) bool {
	value, ok := view[key]
	if !ok || value == nil {
		return false
	}
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return v != ""
	default:
		return true
	}
}
