package execution

// changedInputFindings requires independent evidence of the condition and of
// the previous repair. A shared test command alone is not a condition identity.
func changedInputFindings(prior, current Review, already []string) []string {
	// This hold stops the entire review, so protected musts must first be
	// allowed to follow the existing rework path.
	for i, kind := range current.Kinds {
		if (kind == "security" || kind == "data") && current.Severities[i] == "must" {
			return nil
		}
	}
	list := previousFindingList(prior)
	counts := map[int]int{}
	currents := map[int]int{}
	for _, link := range current.PreviousFindings {
		counts[link.Index]++
		if link.Current != nil {
			currents[*link.Current]++
		}
	}
	var out []string
	for _, link := range current.PreviousFindings {
		if link.Status != "resolved_different_input" || link.Current == nil || currents[*link.Current] != 1 || link.Index < 0 || link.Index >= len(list) || counts[link.Index] != 1 {
			continue
		}
		j := list[link.Index].Source
		if (prior.Kinds[j] != "acceptance" && prior.Kinds[j] != "other") || prior.Severities[j] != "must" || j >= len(prior.FindingSpecs) {
			continue
		}
		a := prior.FindingSpecs[j]
		group, expected, test := reviewTextKey(a.Group), reviewTextKey(a.Expected), reviewTextKey(a.Test)
		if group == "" || expected == "" || test == "" {
			continue
		}
		var matches []int
		for i := range current.Findings {
			if i != *link.Current || (current.Kinds[i] != "acceptance" && current.Kinds[i] != "other") || current.Severities[i] != "must" || i >= len(current.FindingSpecs) {
				continue
			}
			b := current.FindingSpecs[i]
			if group == reviewTextKey(b.Group) && expected == reviewTextKey(b.Expected) && test == reviewTextKey(b.Test) && reviewTextKey(a.Problem) != "" && reviewTextKey(b.Problem) != "" && reviewTextKey(a.Problem) != reviewTextKey(b.Problem) {
				matches = append(matches, i)
			}
		}
		if len(matches) != 1 {
			continue
		}
		finding := current.Findings[matches[0]]
		duplicate := false
		for _, item := range append(already, out...) {
			if item == finding {
				duplicate = true
			}
		}
		if !duplicate {
			out = append(out, "同じ受入条件の別の入力形式について依頼者は解釈を確認してください: "+finding)
		}
	}
	return out
}
