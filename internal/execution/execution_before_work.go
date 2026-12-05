package execution

import (
	"encoding/json"
	"issue-desk-worker/internal/gitwork"
	"issue-desk-worker/internal/intake"
	"issue-desk-worker/internal/journal"
	"strings"
)

const executionBeforeWork = "controller_before_work"

// Code changes wait for implementation prerequisites. Report-only jobs depend
// on all their external observations, as they produce no new code or deployment.
func (p *executionPlan) beforeWork(code, report bool) []string {
	var required []string
	for _, req := range p.Requirements {
		if req.EvidenceKind == "external_check" && (code && req.Phase == "implementation" || !code && report) {
			required = append(required, req.ID)
		}
	}
	return required
}

func beforeWorkEvidence(d Descriptor, required []string, head string) ([]executionReceipt, bool) {
	plan := field[string](d.View, "executionPlanSHA")
	var receipts []executionReceipt
	if !gitwork.ValidSHA(head) || json.Unmarshal(d.View["executionReceipts"], &receipts) != nil {
		return nil, false
	}
	found := make(map[string]executionReceipt, len(required))
	for _, receipt := range receipts {
		if receipt.Generation == nil || *receipt.Generation != d.Generation || receipt.PlanSHA != plan || receipt.Head != head {
			continue
		}
		if found[receipt.Requirement].RecordID != "" || receipt.Source != "controller" || receipt.Status != "passed" || strings.TrimSpace(receipt.RecordID) == "" || strings.TrimSpace(receipt.Detail) == "" {
			found[receipt.Requirement] = executionReceipt{RecordID: "invalid"}
			continue
		}
		found[receipt.Requirement] = receipt
	}
	out := make([]executionReceipt, 0, len(required))
	for _, id := range required {
		if receipt := found[id]; receipt.Status == "passed" {
			out = append(out, receipt)
		} else {
			return nil, false
		}
	}
	return out, true
}

// Only a held result for this waiting phase can yield to a new lease at the
// same generation. Approval holds and final code or report results still replay.
func resumesBeforeWork(d Descriptor, r *journal.Record) bool {
	if d.Generation != r.Generation || r.Stage != "held" || field[string](d.View, "executionWait") != executionBeforeWork ||
		r.Head != d.HeadSHA || !gitwork.ValidSHA(r.Head) || r.ExecutionPlanSHA != field[string](d.View, "executionPlanSHA") {
		return false
	}
	var previous intake.State
	var view map[string]json.RawMessage
	return json.Unmarshal(r.FinalState, &previous) == nil && previous.Status == "held" && previous.HoldReason == "review_held" &&
		previous.HeadSHA == r.Head && json.Unmarshal(previous.View, &view) == nil && field[string](view, "executionWait") == executionBeforeWork
}
