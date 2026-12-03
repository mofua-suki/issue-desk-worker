package execution

import (
	"regexp"
	"strings"
)

var noDiffHeading = regexp.MustCompile(`^#{1,6}\s+受入条件(?:\s|$|[（(])`)
var noDiffListItem = regexp.MustCompile(`^(?:[-*+]\s+|[0-9]+[.)]\s+)(.+)$`)

// The plan is authoritative when present. For an unplanned issue, extract
// explicit acceptance-list entries and inline "受入条件:" text. When no such
// structure exists, require evidence for the entire request instead of
// guessing that it contains no requirements.
func noDiffCriteria(body string) []string {
	var criteria []string
	inSection, sectionFound, inFence := false, false, false
	sectionLevel := 0
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence || strings.HasPrefix(line, ">") {
			continue
		}
		level := len(line) - len(strings.TrimLeft(line, "#"))
		if level > 0 && level <= 6 && len(line) > level && (line[level] == ' ' || line[level] == '\t') {
			if noDiffHeading.MatchString(line) {
				inSection, sectionFound, sectionLevel = true, true, level
			} else if inSection && level <= sectionLevel {
				inSection = false
			}
			continue
		}
		if inSection {
			if match := noDiffListItem.FindStringSubmatch(line); len(match) > 0 {
				criteria = append(criteria, strings.TrimSpace(match[1]))
			} else if line != "" {
				criteria = append(criteria, line)
			}
			continue
		}
		for _, prefix := range []string{"受入条件:", "受入条件："} {
			if strings.HasPrefix(line, prefix) {
				condition := strings.TrimSpace(strings.TrimPrefix(line, prefix))
				if condition != "" {
					criteria = append(criteria, condition)
				}
			}
		}
	}
	if len(criteria) == 0 && !sectionFound && strings.TrimSpace(body) != "" {
		criteria = append(criteria, strings.TrimSpace(body))
	}
	return criteria
}
