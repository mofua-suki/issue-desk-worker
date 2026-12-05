package execution

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"issue-desk-worker/internal/journal"
)

// The review is bound to the request and head by ReviewBaseline. A missing or
// older review is not affirmative evidence, even if its decision was approve.
var noDiffFileLine = regexp.MustCompile(`([^\s:]+):([1-9][0-9]*)`)
var noDiffTestName = regexp.MustCompile(`\bTest[A-Za-z0-9_]+\b`)

func (e *Executor) noDiffProblems(ctx context.Context, d Descriptor, r *journal.Record, raw json.RawMessage, body string) []string {
	var result map[string]json.RawMessage
	if json.Unmarshal(raw, &result) == nil && hasJSON(result["independentReviews"]) {
		var reviews []json.RawMessage
		if json.Unmarshal(result["independentReviews"], &reviews) != nil || len(reviews) != 2 {
			return []string{"2件の独立レビューの根拠を確認できません"}
		}
		var problems []string
		for i, item := range reviews {
			_, normalized := normalizeReview(item)
			for _, problem := range e.noDiffReviewProblems(ctx, d, r, normalized, body) {
				problems = append(problems, fmt.Sprintf("レビュー%d: %s", i+1, problem))
			}
		}
		return problems
	}
	return e.noDiffReviewProblems(ctx, d, r, raw, body)
}

func (e *Executor) noDiffReviewProblems(ctx context.Context, d Descriptor, r *journal.Record, raw json.RawMessage, body string) []string {
	var review Review
	if json.Unmarshal(raw, &review) != nil || !review.Approved() {
		return []string{"受入条件を確認したレビューがありません"}
	}
	problems := append([]string{}, review.AcceptanceUnmet...)
	plan, err := parseExecutionPlan(d)
	if err != nil {
		return append(problems, "受入条件の実行計画を確認できません")
	}
	evidence := map[string]string{}
	for _, item := range review.AcceptanceEvidence {
		key := strings.TrimSpace(item.Criterion)
		if key == "" {
			problems = append(problems, "受入条件が空です")
			continue
		}
		if _, exists := evidence[key]; exists {
			problems = append(problems, "受入条件の根拠が重複しています: "+key)
		}
		evidence[key] = strings.TrimSpace(item.Evidence)
	}
	if len(evidence) == 0 {
		problems = append(problems, "受入条件ごとの根拠がありません")
	}
	check := func(criterion, proof string) {
		if !e.noDiffFileExists(ctx, r, proof) && !noDiffTestPassed(r, proof) {
			problems = append(problems, "対象版の根拠がありません: "+criterion)
		}
	}
	if plan == nil {
		criteria := noDiffCriteria(body)
		if len(criteria) == 0 {
			problems = append(problems, "依頼の受入条件を列挙できません")
		}
		for _, criterion := range criteria {
			check(criterion, evidence[criterion])
		}
		for criterion := range evidence {
			if !strings.Contains(body, criterion) {
				problems = append(problems, "依頼本文にない受入条件です: "+criterion)
			}
		}
	} else {
		var receipts []executionReceipt
		_ = json.Unmarshal(d.View["executionReceipts"], &receipts)
		seen := map[string]bool{}
		for _, requirement := range plan.Requirements {
			if seen[requirement.ID] {
				problems = append(problems, "受入条件IDが重複しています: "+requirement.ID)
			}
			seen[requirement.ID] = true
			check(requirement.ID+" "+requirement.Criterion, evidence[requirement.ID])
			if requirement.EvidenceKind == "external_check" || requirement.EvidenceKind == "report_comment" {
				count := 0
				for _, receipt := range receipts {
					if receipt.Requirement == requirement.ID && receipt.Generation != nil && *receipt.Generation == r.Generation && receipt.PlanSHA == field[string](d.View, "executionPlanSHA") && receipt.Head == r.Head && receipt.Status == "passed" && receipt.Source == requirement.Owner && strings.TrimSpace(receipt.RecordID) != "" && strings.TrimSpace(receipt.Detail) != "" {
						count++
					}
				}
				if count != 1 {
					problems = append(problems, fmt.Sprintf("未完了の%s: %s %s", requirement.EvidenceKind, requirement.ID, requirement.Criterion))
				}
			}
		}
	}
	problems = append(problems, noDiffObservationProblems(review, evidence)...)
	return problems
}

func (x *executionRun) checkNoDiffClose() stageOutcome {
	problems := x.e.noDiffProblems(x.ctx, x.d, x.r, x.r.Review, x.issue.Body)
	if head, err := x.e.testHead(x.ctx, x.r); err != nil || head != x.r.Head || !x.e.noDiffSameTree(x.ctx, x.r) {
		problems = append(problems, "レビュー対象が既定ブランチの対象版と一致しません")
	}
	if len(problems) == 0 {
		return proceed()
	}
	var review Review
	_ = json.Unmarshal(x.r.Review, &review)
	review.Decision = "hold"
	review.Findings = append(review.Findings, problems...)
	for range problems {
		review.Kinds = append(review.Kinds, "acceptance")
		review.Severities = append(review.Severities, "minor")
	}
	var saved map[string]json.RawMessage
	if json.Unmarshal(x.r.Review, &saved) != nil || saved == nil {
		saved = map[string]json.RawMessage{}
	}
	saved["decision"] = encode(review.Decision)
	saved["findings"] = encode(review.Findings)
	saved["findingKinds"] = encode(review.Kinds)
	saved["findingSeverities"] = encode(review.Severities)
	x.r.Review = encode(saved)
	// Do not let the unchanged approved baseline bypass the next review.
	x.r.ReviewBaseline = nil
	x.r.NoDiffClose = nil
	return x.reworkAfterReview(review, nil)
}

// A recovered close cannot reuse evidence after the default branch moved.
func (e *Executor) noDiffTargetMatches(ctx context.Context, repo, branch, base string) bool {
	var response struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	return e.Gitea.Request(ctx, "GET", branchRoute(repo, branch), nil, &response) == nil && response.Commit.ID == base
}

// Only a line in the reviewed tree is accepted as a file reference. Reject
// symlinks escaping the workspace and unreadable or missing line numbers.
func (e *Executor) noDiffFileExists(ctx context.Context, r *journal.Record, proof string) bool {
	tree := r.Tree
	if tree == "" {
		return false
	}
	root, err := filepath.EvalSymlinks(tree)
	if err != nil {
		return false
	}
	for _, match := range noDiffFileLine.FindAllStringSubmatch(proof, -1) {
		name := strings.Trim(match[1], "`\"'()[]")
		name = filepath.Clean(name)
		slashName := filepath.ToSlash(name)
		line, err := strconv.Atoi(match[2])
		if err != nil || line > 1000000 || filepath.IsAbs(name) || credentialPath(slashName) || filepath.Base(name) == ".env" || slashName == ".git" || strings.HasPrefix(slashName, ".git/") {
			continue
		}
		if !e.noDiffTracked(ctx, r, slashName) {
			continue
		}
		path, err := filepath.EvalSymlinks(filepath.Join(root, name))
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		resolvedName := filepath.ToSlash(rel)
		if credentialPath(resolvedName) || filepath.Base(rel) == ".env" || resolvedName == ".git" || strings.HasPrefix(resolvedName, ".git/") || !e.noDiffTracked(ctx, r, resolvedName) {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		info, err = f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			f.Close()
			continue
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 4096), 4<<20)
		found := false
		for n := 1; scanner.Scan(); n++ {
			if n == line {
				found = true
				break
			}
		}
		f.Close()
		if found {
			return true
		}
	}
	return false
}

func noDiffTestPassed(r *journal.Record, proof string) bool {
	var result TestResult
	if json.Unmarshal(r.Test, &result) != nil || !result.Passed || testEvidenceReason(result, r.Head, r.Base) != "" {
		return false
	}
	for _, name := range noDiffTestName.FindAllString(proof, -1) {
		for _, line := range strings.Split(result.Detail, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "--- PASS: ") {
				fields := strings.Fields(line)
				if len(fields) >= 3 && fields[2] == name {
					return true
				}
			}
			var event struct {
				Action string `json:"Action"`
				Test   string `json:"Test"`
			}
			if json.Unmarshal([]byte(line), &event) == nil && event.Action == "pass" && event.Test == name {
				return true
			}
		}
	}
	return false
}

func (e *Executor) noDiffSameTree(ctx context.Context, r *journal.Record) bool {
	if r.Head == "" || r.Base == "" {
		return false
	}
	result, err := e.gitConfig().Local(ctx, r.Tree, 10*time.Second, "diff", "--quiet", "--no-ext-diff", "--no-textconv", r.Base, r.Head, "--")
	return err == nil && result.Code == 0
}

// Re-read admission data and receipts before closing; a lease fence alone does
// not establish that the request or an external receipt is unchanged.
func (e *Executor) noDiffAdmissionCurrent(ctx context.Context, d Descriptor, r *journal.Record, title, body, requestHash string, review json.RawMessage, epoch int64) bool {
	var response struct {
		Job struct {
			Descriptor
			Status     string `json:"status"`
			LeaseHost  string `json:"leaseHost"`
			LeaseEpoch int64  `json:"leaseEpoch"`
		} `json:"job"`
	}
	if e.API.Call(ctx, "GET", fmt.Sprintf("/api/v1/jobs/%d", d.ID), nil, &response) != nil {
		return false
	}
	current := response.Job
	if current.ID != d.ID || current.Repo != d.Repo || current.Issue != d.Issue || current.Generation != d.Generation || (current.HeadSHA != "" && current.HeadSHA != r.Head) || current.Status != "running" || current.LeaseHost != e.Config.Host || current.LeaseEpoch != epoch {
		return false
	}
	if reviewRequestHash(current.Descriptor, title, body) != requestHash {
		return false
	}
	return len(e.noDiffProblems(ctx, current.Descriptor, r, review, body)) == 0
}

func (e *Executor) noDiffTracked(ctx context.Context, r *journal.Record, name string) bool {
	result, err := e.gitConfig().Local(ctx, r.Tree, 10*time.Second, "ls-files", "--error-unmatch", "--", ":(literal)"+name)
	return err == nil && result.Code == 0
}

func (x *executionRun) noDiffStillCurrent() bool {
	if !x.e.noDiffTargetMatches(x.ctx, x.d.Repo, x.r.TargetBase, x.r.Base) {
		return false
	}
	issue, err := x.e.Gitea.Issue(x.ctx, x.d.Repo, x.d.Issue)
	if err != nil || issue.State != "open" || hasJSON(issue.PullRequest) || reviewRequestHash(x.d, issue.Title, issue.Body) != x.requestHash {
		return false
	}
	return x.e.noDiffAdmissionCurrent(x.ctx, x.d, x.r, issue.Title, issue.Body, x.requestHash, x.r.Review, x.r.Epoch)
}
