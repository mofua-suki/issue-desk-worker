package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"issue-desk-worker/internal/gitwork"
)

func (c *WorkspaceCleaner) cleanupBranches(ctx context.Context, eligible []string, config gitwork.Config) {
	if len(eligible) == 0 || ctx.Err() != nil {
		return
	}
	c.nextBranchRepo %= len(eligible)
	repo := eligible[c.nextBranchRepo]
	mirror := filepath.Join(config.Root, "control", "repos", strings.ReplaceAll(repo, "/", "__")+".git")
	if _, err := os.Lstat(mirror); err != nil {
		c.nextBranchRepo++
		return
	}
	info, err := c.Executor.Gitea.Repo(ctx, repo)
	if err != nil || info.DefaultBranch == "" {
		c.nextBranchRepo++
		return
	}
	// 記録は片付け1回につき1度だけ読む。枝ごとに全 journal と全依頼記録を読むと、記録が増えるほど
	// 仕事の取得の前の片付けが長くなるため。
	var usage *branchUsage
	cursor, err := gitwork.CleanupLocalBranches(ctx, config, repo, c.branchCursor, workspaceCleanupLimit, func(branch string) (bool, error) {
		if branch == info.DefaultBranch {
			return false, nil
		}
		if usage == nil {
			usage = c.loadBranchUsage(repo)
		}
		return usage.unused(branch)
	}, func(branch string) {
		key := repo + "\x00" + branch
		if c.keptBranches == nil {
			c.keptBranches = map[string]bool{}
		}
		if !c.keptBranches[key] {
			c.keptBranches[key] = true
			fmt.Fprintln(os.Stderr, "リモートから辿れないローカルブランチを残します")
		}
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "ローカルブランチの片付けを見送りました")
	}
	c.branchCursor = cursor
	if cursor == "" {
		c.nextBranchRepo++
	}
}

type branchRecord struct {
	branch   string
	pr       int64
	complete bool
}

type branchRequest struct {
	base, branch, kind string
	finished           bool
	number             int64
}

// branchUsage は、あるリポジトリの仕事の記録と依頼の記録のうち、枝の片付けの判定に使う部分。
type branchUsage struct {
	targetBases map[string]bool
	records     []branchRecord
	requests    []branchRequest
	err         error
}

func (c *WorkspaceCleaner) loadBranchUsage(repo string) *branchUsage {
	e := c.Executor
	u := &branchUsage{targetBases: map[string]bool{}}
	ids, err := e.Store.IDs()
	if err != nil {
		u.err = err
		return u
	}
	for _, id := range ids {
		r, err := e.Store.Load(id)
		if err != nil || r == nil {
			u.err = errors.New("unreadable job")
			return u
		}
		if !strings.EqualFold(r.Repo, repo) {
			continue
		}
		u.targetBases[r.TargetBase] = true
		u.records = append(u.records, branchRecord{r.Branch, r.PR, cleanupComplete(r)})
	}
	files, err := filepath.Glob(filepath.Join(e.Config.RuntimeDir, "state", "requests", "*.json"))
	if err != nil {
		u.err = err
		return u
	}
	for _, file := range files {
		id := strings.TrimSuffix(filepath.Base(file), ".json")
		if !gitwork.ValidRequestID(id) {
			u.err = errors.New("invalid request")
			return u
		}
		p, err := e.savedRequest(id)
		if err != nil || p == nil || p.Request.ID != id || p.Request.Repo == "" {
			u.err = errors.New("unreadable request")
			return u
		}
		if !strings.EqualFold(p.Request.Repo, repo) {
			continue
		}
		request := branchRequest{base: p.Base, branch: p.Branch, kind: p.Request.Kind, finished: p.Stage == "result" && len(p.Result) != 0}
		if !request.finished {
			var payload struct {
				Number int64 `json:"number"`
			}
			if len(p.Request.Payload) != 0 && json.Unmarshal(p.Request.Payload, &payload) != nil {
				u.err = errors.New("unreadable request payload")
				return u
			}
			request.number = payload.Number
		}
		u.requests = append(u.requests, request)
	}
	return u
}

// unused は、枝がどの仕事・依頼にも使われていないかを返す。記録を読めなかったときは消さない。
func (u *branchUsage) unused(branch string) (bool, error) {
	if u.err != nil {
		return false, u.err
	}
	if u.targetBases[branch] {
		return false, nil
	}
	for _, r := range u.records {
		if !r.complete && r.branch == branch {
			return false, nil
		}
		if r.branch == branch && r.pr > 0 {
			for _, other := range u.records {
				if !other.complete && other.pr == r.pr {
					return false, nil
				}
			}
		}
	}
	for _, p := range u.requests {
		if p.base == branch {
			return false, nil
		}
		if p.finished {
			continue
		}
		if p.branch == "" || p.branch == branch {
			return false, nil
		}
		if p.kind == "merge_manual" && p.number <= 0 {
			return false, nil
		}
		for _, record := range u.records {
			if record.branch == branch && record.pr > 0 && record.pr == p.number {
				return false, nil
			}
		}
	}
	return true, nil
}
