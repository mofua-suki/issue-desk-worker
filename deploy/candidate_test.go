package deploy

import (
	"strings"
	"testing"
	"time"
)

func fixture() (Candidate, Evidence, time.Time) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	c := Candidate{Digest: "sha256:" + strings.Repeat("a", 64), CLIs: []Component{{Name: "codex", Version: "1"}, {Name: "claude", Version: "2"}, {Name: "agy", Version: "3"}}, Dependencies: []Component{{Ecosystem: "npm", Name: "dependency", Version: "4"}}, DependenciesComplete: true}
	e := Evidence{Digest: c.Digest, CLIs: append([]Component{}, c.CLIs...), Source: "scanner", ObservedAt: now.Add(-time.Hour), FreshUntil: now.Add(time.Hour)}
	for _, x := range append(append([]Component{}, c.CLIs...), c.Dependencies...) {
		e.Assessments = append(e.Assessments, Assessment{Component: x, Status: "clear"})
	}
	return c, e, now
}
func TestCandidateVulnerabilityDecision(t *testing.T) {
	cases := []struct {
		name, want, reason string
		change             func(*Candidate, *Evidence, time.Time)
	}{
		{"fixed", "complete", "", func(*Candidate, *Evidence, time.Time) {}},
		{"vulnerable", "rejected", "affected: codex@1", func(_ *Candidate, e *Evidence, _ time.Time) {
			e.Assessments[0].Status = "affected"
			e.Assessments[0].Reason = "CVE-1"
		}},
		{"dependencies missing", "incomplete", "dependency inventory incomplete", func(c *Candidate, _ *Evidence, _ time.Time) { c.DependenciesComplete = false }},
		{"dependency version missing", "incomplete", "component identification missing", func(c *Candidate, _ *Evidence, _ time.Time) { c.Dependencies[0].Version = "" }},
		{"ecosystem missing", "incomplete", "dependency ecosystem missing", func(c *Candidate, _ *Evidence, _ time.Time) { c.Dependencies[0].Ecosystem = "" }},
		{"ecosystem mismatch", "incomplete", "assessment missing: dependency@4", func(_ *Candidate, e *Evidence, _ time.Time) { e.Assessments[3].Component.Ecosystem = "Go" }},
		{"unlisted affected", "rejected", "unlisted@1.0: CVE-2026-1", func(_ *Candidate, e *Evidence, _ time.Time) {
			e.Assessments = append(e.Assessments, Assessment{Component: Component{Name: "unlisted", Version: "1.0"}, Status: "affected", Reason: "CVE-2026-1"})
		}},
		{"unlisted unknown", "incomplete", "unlisted@1.0", func(_ *Candidate, e *Evidence, _ time.Time) {
			e.Assessments = append(e.Assessments, Assessment{Component: Component{Name: "unlisted", Version: "1.0"}, Status: "unknown", Reason: "metadata missing"})
		}},
		{"unlisted clear", "incomplete", "unlisted@1.0", func(_ *Candidate, e *Evidence, _ time.Time) {
			e.Assessments = append(e.Assessments, Assessment{Component: Component{Name: "unlisted", Version: "1.0"}, Status: "clear"})
		}},
		{"fetch failed", "incomplete", "network", func(_ *Candidate, e *Evidence, _ time.Time) { e.Error = "network" }},
		{"unknown applicability", "incomplete", "applicability unknown: agy@3", func(_ *Candidate, e *Evidence, _ time.Time) {
			e.Assessments[2].Status = "unknown"
			e.Assessments[2].Reason = "metadata missing"
		}},
		{"stale", "incomplete", "stale", func(_ *Candidate, e *Evidence, n time.Time) { e.FreshUntil = n.Add(-time.Second) }},
		{"missing assessment", "incomplete", "assessment missing: dependency@4", func(_ *Candidate, e *Evidence, _ time.Time) { e.Assessments = e.Assessments[:3] }},
		{"same name missing Go assessment", "incomplete", "assessment missing: dependency@4 (Go)", func(c *Candidate, _ *Evidence, _ time.Time) {
			c.Dependencies = append(c.Dependencies, Component{Ecosystem: "Go", Name: "dependency", Version: "4"})
		}},
		{"same name affected Go dependency", "rejected", "affected: dependency@4 (Go): CVE-2026-2", func(c *Candidate, e *Evidence, _ time.Time) {
			component := Component{Ecosystem: "Go", Name: "dependency", Version: "4"}
			c.Dependencies = append(c.Dependencies, component)
			e.Assessments = append(e.Assessments, Assessment{Component: component, Status: "affected", Reason: "CVE-2026-2"})
		}},
		{"duplicate dependency", "incomplete", "duplicate component: dependency@4 (npm)", func(c *Candidate, _ *Evidence, _ time.Time) {
			c.Dependencies = append(c.Dependencies, c.Dependencies[0])
		}},
		{"unknown dependency", "incomplete", "applicability unknown: dependency@4 (npm): metadata missing", func(_ *Candidate, e *Evidence, _ time.Time) {
			e.Assessments[3].Status, e.Assessments[3].Reason = "unknown", "metadata missing"
		}},
		{"invalid dependency assessment", "incomplete", "invalid assessment: dependency@4 (npm)", func(_ *Candidate, e *Evidence, _ time.Time) {
			e.Assessments[3].Status = "invalid"
		}},
		{"duplicate dependency assessments", "incomplete", "duplicate assessments: dependency@4 (npm)", func(_ *Candidate, e *Evidence, _ time.Time) {
			e.Assessments = append(e.Assessments, e.Assessments[3])
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, e, n := fixture()
			tc.change(&c, &e, n)
			d := DecideCandidate(c, e, n)
			if d.Status != tc.want || (tc.reason != "" && !strings.Contains(strings.Join(d.Reasons, ";"), tc.reason)) {
				t.Fatalf("decision: %+v", d)
			}
		})
	}
}
func TestCandidateEvidenceBinding(t *testing.T) {
	c, e, n := fixture()
	d := DecideCandidate(c, e, n)
	if d.Status != "complete" || d.Candidate.Digest != c.Digest || len(d.Candidate.CLIs) != 3 || len(d.Candidate.Dependencies) != 1 || d.Evidence.Source != e.Source || !d.Evidence.ObservedAt.Equal(e.ObservedAt) {
		t.Fatalf("evidence lost: %+v", d)
	}
	c.CLIs[0].Version = "changed"
	c.Dependencies[0].Version = "changed"
	e.CLIs[0].Version = "changed"
	e.Assessments[0].Status = "changed"
	if d.Candidate.CLIs[0].Version != "1" || d.Candidate.Dependencies[0].Version != "4" || d.Evidence.CLIs[0].Version != "1" || d.Evidence.Assessments[0].Status != "clear" {
		t.Fatalf("evidence mutated: %+v", d)
	}
	c, e, n = fixture()
	t.Run("digest mismatch", func(t *testing.T) {
		e.Digest = "sha256:" + strings.Repeat("b", 64)
		if got := DecideCandidate(c, e, n); got.Status == "complete" {
			t.Fatalf("mismatch passed: %+v", got)
		}
	})
	t.Run("version mismatch", func(t *testing.T) {
		_, e, n := fixture()
		e.CLIs[1].Version = "other"
		if got := DecideCandidate(c, e, n); got.Status == "complete" {
			t.Fatalf("mismatch passed: %+v", got)
		}
	})
}
