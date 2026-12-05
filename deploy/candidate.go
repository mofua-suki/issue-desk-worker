// Package deploy defines the candidate vulnerability evidence contract.
package deploy

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Component identifies an installed CLI or one of its discovered dependencies.
type Component struct {
	Ecosystem string `json:"ecosystem,omitempty"`
	Name      string `json:"name"`
	Version   string `json:"version"`
}

// Candidate describes the actual image contents, not the desired build versions.
type Candidate struct {
	Digest               string      `json:"digest"`
	CLIs                 []Component `json:"clis"`
	Dependencies         []Component `json:"dependencies"`
	DependenciesComplete bool        `json:"dependenciesComplete"`
}

// Assessment is the scanner's determination for one identified component.
type Assessment struct {
	Component Component `json:"component"`
	Status    string    `json:"status"`
	Reason    string    `json:"reason"`
}

// Evidence is supplied by a scanner or advisory adapter. FreshUntil is the source's
// freshness boundary; no vulnerability range interpretation is performed here.
type Evidence struct {
	Digest      string       `json:"digest"`
	CLIs        []Component  `json:"clis"`
	Source      string       `json:"source"`
	ObservedAt  time.Time    `json:"observedAt"`
	FreshUntil  time.Time    `json:"freshUntil"`
	Error       string       `json:"error,omitempty"`
	Assessments []Assessment `json:"assessments"`
}

// Decision preserves the supplied evidence and describes every reason a candidate
// cannot be considered fully checked.
type Decision struct {
	Status    string    `json:"status"`
	Candidate Candidate `json:"candidate"`
	Evidence  Evidence  `json:"evidence"`
	Reasons   []string  `json:"reasons"`
}

var imageDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func componentIdentifier(c Component) string {
	identifier := c.Name + "@" + c.Version
	if c.Ecosystem != "" {
		identifier += " (" + c.Ecosystem + ")"
	}
	return identifier
}

// DecideCandidate treats missing, ambiguous, stale or mismatched evidence as
// insufficient. A confirmed applicable vulnerability always blocks adoption.
func DecideCandidate(c Candidate, e Evidence, now time.Time) Decision {
	c.CLIs = append([]Component(nil), c.CLIs...)
	c.Dependencies = append([]Component(nil), c.Dependencies...)
	e.CLIs = append([]Component(nil), e.CLIs...)
	e.Assessments = append([]Assessment(nil), e.Assessments...)
	d := Decision{Status: "complete", Candidate: c, Evidence: e, Reasons: []string{}}
	incomplete := func(s string) {
		d.Reasons = append(d.Reasons, s)
		if d.Status != "rejected" {
			d.Status = "incomplete"
		}
	}
	reject := func(s string) { d.Reasons = append(d.Reasons, s); d.Status = "rejected" }
	if !imageDigest.MatchString(c.Digest) {
		incomplete("candidate digest missing or invalid")
	}
	if c.Digest != e.Digest || !imageDigest.MatchString(e.Digest) {
		incomplete("evidence digest does not match candidate")
	}
	if strings.TrimSpace(e.Source) == "" {
		incomplete("inspection source missing")
	}
	if now.IsZero() || e.ObservedAt.IsZero() || e.ObservedAt.After(now) {
		incomplete("inspection time missing or in the future")
	}
	if e.FreshUntil.IsZero() || e.FreshUntil.Before(now) || e.FreshUntil.Before(e.ObservedAt) {
		incomplete("inspection database is stale or freshness unknown")
	}
	if e.Error != "" {
		incomplete("inspection failed: " + e.Error)
	}
	if !c.DependenciesComplete {
		incomplete("dependency inventory incomplete")
	}
	expected := map[string]bool{"codex": true, "claude": true, "agy": true}
	actual := map[string]string{}
	for _, x := range c.CLIs {
		if !expected[x.Name] {
			incomplete("unexpected CLI: " + x.Name)
			continue
		}
		if _, ok := actual[x.Name]; ok {
			incomplete("duplicate CLI: " + x.Name)
		}
		actual[x.Name] = x.Version
		if strings.TrimSpace(x.Version) == "" {
			incomplete("CLI version missing: " + x.Name)
		}
	}
	scanned := map[string]string{}
	for _, x := range e.CLIs {
		if !expected[x.Name] {
			incomplete("unexpected evidence CLI: " + x.Name)
			continue
		}
		if _, ok := scanned[x.Name]; ok {
			incomplete("duplicate evidence CLI: " + x.Name)
		}
		scanned[x.Name] = x.Version
	}
	for _, name := range []string{"codex", "claude", "agy"} {
		if actual[name] == "" {
			incomplete("candidate CLI identification missing: " + name)
		}
		if scanned[name] == "" || scanned[name] != actual[name] {
			incomplete("evidence CLI version missing or mismatched: " + name)
		}
	}
	for _, x := range c.Dependencies {
		if strings.TrimSpace(x.Ecosystem) == "" {
			incomplete("dependency ecosystem missing: " + x.Name + "@" + x.Version)
		}
	}
	components := append(append([]Component{}, c.CLIs...), c.Dependencies...)
	seen := map[Component]bool{}
	for _, x := range components {
		if strings.TrimSpace(x.Name) == "" || strings.TrimSpace(x.Version) == "" {
			incomplete(fmt.Sprintf("component identification missing: %s %s", x.Name, x.Version))
			continue
		}
		if seen[x] {
			incomplete("duplicate component: " + componentIdentifier(x))
			continue
		}
		seen[x] = true
		matches := 0
		for _, a := range e.Assessments {
			if a.Component == x {
				matches++
				switch a.Status {
				case "affected":
					reject("affected: " + componentIdentifier(x) + ": " + a.Reason)
				case "clear":
				case "unknown":
					incomplete("applicability unknown: " + componentIdentifier(x) + ": " + a.Reason)
				default:
					incomplete("invalid assessment: " + componentIdentifier(x))
				}
			}
		}
		if matches == 0 {
			incomplete("assessment missing: " + componentIdentifier(x))
		}
		if matches > 1 {
			incomplete("duplicate assessments: " + componentIdentifier(x))
		}
	}
	for _, a := range e.Assessments {
		if !seen[a.Component] {
			identifier := componentIdentifier(a.Component)
			if a.Status == "affected" {
				reject("unmatched affected: " + identifier + ": " + a.Reason)
			} else {
				incomplete("unmatched assessment: " + identifier + ": " + a.Reason)
			}
		}
	}
	return d
}
