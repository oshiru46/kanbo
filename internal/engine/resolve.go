package engine

import (
	"context"
	"errors"
	"strings"

	"kanbo/internal/store"
)

// Settling a conflict. Work that cannot be taken in because the branch it started from has changed in the
// same places used to leave the human two choices: merge by hand, or throw it away. Asked to, Kanbo now
// lets an agent make the two fit: the branch the work started from is merged into the work branch, in a
// worktree, the agent settles what conflicts, Kanbo commits the merge, and the work is then taken in like
// any other. The user's own checkout is not touched until that last step.

// mergeConflict is what a step that settles a conflict is told about it.
type mergeConflict struct {
	Into  string   `json:"into"`  // the branch the work goes into, merged into the work branch here
	Files []string `json:"files"` // the files with conflicts in them
}

// Resolve is the human asking for the conflict between a task's work and the branch it started from to be
// settled, and the work taken in. It starts a round of one step on the task; the outcome shows there.
func (e *Engine) Resolve(ctx context.Context, taskID string) error {
	defer e.OnChange()
	groups, err := e.branchGroups(ctx, taskID)
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		return errors.New("マージするブランチがありません")
	}
	if len(groups) > 1 {
		return errors.New("このタスクにはマージ待ちのブランチが複数あります。1つずつ、マージするか捨てるかを決めてください")
	}
	g := groups[0]
	switch {
	case g.root == "" || !hasBranch(ctx, g.h, g.root, g.branch):
		return errGone
	case inUse(ctx, g.h, g.root, g.branch):
		return errors.New("このブランチでは、まだステップが作業中です")
	}
	// The step works where the task's work was done: the same repository, environment and agent.
	open, err := e.Store.OpenBranchSteps(ctx, taskID)
	if err != nil {
		return err
	}
	last := open[len(open)-1]
	if _, why := e.target(ctx, last.Repo, last.EnvID, last.Agent); why != "" {
		return errors.New("衝突を解消するステップを実行できません：" + why)
	}
	sources, err := e.Store.RoundSources(ctx, taskID)
	if err != nil {
		return err
	}
	if err := e.Store.RestartTask(ctx, taskID, "衝突の解消を始めました："+g.branch); err != nil {
		if errors.Is(err, store.ErrBadState) {
			return errors.New("このタスクは、今は作業をやり直せる状態ではありません（完了したタスクや、作業中のタスクではできません）")
		}
		return err
	}
	root, err := e.Store.BeginRound(ctx, taskID, sources)
	if err != nil {
		return err
	}
	return e.Store.CreatePlan(ctx, root.ID, store.CategoryCoding, []store.PlanPart{{
		Key: "resolve", Title: "衝突を解消する", Category: store.CategoryCoding, Action: store.ActionResolve,
		Instructions: "作業用ブランチ " + g.branch + " の変更が、マージ先のブランチの変更と衝突しました。Kanbo がマージ先を作業用ブランチに合流させた状態にしてあります。入力の `merge_conflict` と、システムプロンプトの「衝突を解消する」に従って、衝突を解消してください。",
		Resource:     store.RepoResource(last.Repo), Repo: last.Repo,
		Route: store.Route{EnvID: last.EnvID, Agent: last.Agent, Note: "このタスクの作業をした実行環境"},
	}})
}

// startMerge merges the branch the work started from into the work branch, in its worktree. It returns
// the name of that branch and its commit, and the files left in conflict: none when the two fitted by
// themselves, in which case the merge is already committed.
func startMerge(ctx context.Context, h host, root, wt, branch string) (base, baseAt string, files []string, err error) {
	base, _ = h.git(ctx, root, "config", "--get", "branch."+branch+"."+baseKey)
	if base == "" {
		base, _ = h.git(ctx, root, "symbolic-ref", "--quiet", "--short", "HEAD")
	}
	if base == "" || !hasBranch(ctx, h, root, base) {
		return "", "", nil, errors.New("マージ先のブランチが分かりません")
	}
	baseAt, _ = h.git(ctx, root, "rev-parse", "refs/heads/"+base)
	out, err := h.gitAllSigned(ctx, wt, "merge "+base+" into "+branch, "merge", "--no-verify", "--no-edit", base)
	if err == nil {
		return base, baseAt, nil, nil
	}
	conflicts, _ := h.git(ctx, wt, "diff", "--name-only", "--diff-filter=U")
	if conflicts == "" {
		if _, e := h.git(ctx, wt, "rev-parse", "--verify", "--quiet", "MERGE_HEAD"); e == nil {
			h.git(ctx, wt, "merge", "--abort")
		}
		if i := strings.LastIndexByte(out, '\n'); i >= 0 {
			out = out[i+1:]
		}
		return "", "", nil, errors.New("git merge に失敗しました（" + out + "）")
	}
	return base, baseAt, strings.Split(conflicts, "\n"), nil
}

// markersLeft names the files, among those that were in conflict, that still carry a conflict marker.
func markersLeft(ctx context.Context, h host, wt string, files []string) []string {
	var left []string
	for _, f := range files {
		text, err := h.readFile(ctx, h.join(wt, f))
		if err != nil {
			continue // removed: one way of settling it
		}
		for _, line := range strings.Split(string(text), "\n") {
			if strings.HasPrefix(line, "<<<<<<< ") || strings.HasPrefix(line, ">>>>>>> ") {
				left = append(left, f)
				break
			}
		}
	}
	return left
}
