package engine

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"kanbo/internal/store"
)

// Taking finished work in. The human should not have to merge by hand: once the parts of a task are done,
// Kanbo merges the work branch into the branch it was started from and removes it. Whenever that cannot be
// done without risk (a conflict, overlapping uncommitted changes, a failed step), nothing is touched, the
// branch stays, and the human decides on the screen: take it in, or throw it away.

// The branch a work branch started from is kept in the repository's own configuration, next to the branch:
// git removes it together with the branch.
const baseKey = "kanbo-base"

var (
	errGone = errors.New("ブランチはもうありません（手作業で取り込んだか、削除されています）")
	// One landing at a time: two merges into the same checkout must not overlap.
	landMu sync.Mutex
)

func hasBranch(ctx context.Context, h host, root, branch string) bool {
	_, err := h.git(ctx, root, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

// inUse reports whether a worktree has the branch checked out: a step is working on it right now.
func inUse(ctx context.Context, h host, root, branch string) bool {
	list, _ := h.git(ctx, root, "worktree", "list", "--porcelain")
	for _, line := range strings.Split(list, "\n") {
		if strings.TrimSpace(line) == "branch refs/heads/"+branch {
			return true
		}
	}
	return false
}

// merge takes the work branch into the branch it started from and removes it. On any problem the
// repository is left as it was. manual is the human asking for it: then a branch whose origin is unknown
// goes into whatever the repository has checked out.
func merge(ctx context.Context, h host, root, branch string, manual bool) (into, from, to, note string, err error) {
	if !hasBranch(ctx, h, root, branch) {
		return "", "", "", "", errGone
	}
	if inUse(ctx, h, root, branch) {
		return "", "", "", "", errors.New("このブランチでは、まだステップが作業中です")
	}
	base, _ := h.git(ctx, root, "config", "--get", "branch."+branch+"."+baseKey)
	cur, _ := h.git(ctx, root, "symbolic-ref", "--quiet", "--short", "HEAD")
	if base == "" {
		if !manual || cur == "" {
			return "", "", "", "", errors.New("取り込み先のブランチが分かりません")
		}
		base = cur
	}
	if !hasBranch(ctx, h, root, base) {
		return "", "", "", "", errors.New("取り込み先のブランチ " + base + " がもうありません")
	}
	from, _ = h.git(ctx, root, "rev-parse", "refs/heads/"+base)
	// The human's own uncommitted edits to files the branch also changes would stop the merge. When the human
	// asks for it they are set aside for the merge and put back after; Kanbo by itself leaves them alone.
	var stash string
	var stashed []string
	if cur == base {
		if overlap := overlapping(ctx, h, root, branch); len(overlap) > 0 {
			if !manual {
				return "", "", "", "", errors.New("リポジトリに、取り込む変更と重なる未コミットの変更があります（" + strings.Join(overlap, "、") + "）。画面の「取り込む」を押すと、退避して取り込みます")
			}
			stash, err = stashFiles(ctx, h, root, overlap)
			if err != nil {
				return "", "", "", "", errors.New("未コミットの変更（" + strings.Join(overlap, "、") + "）を退避できませんでした：" + err.Error())
			}
			stashed = overlap
		}
	}
	// failed puts the set-aside edits back, so that a failed merge leaves the repository as it was.
	failed := func(e error) error {
		if stash != "" {
			if _, err := h.git(ctx, root, "stash", "apply", stash); err != nil {
				return errors.New(e.Error() + "。退避した変更は git stash（" + short(stash) + "）に残っています")
			}
			dropStash(ctx, h, root, stash)
		}
		return e
	}
	if cur != base {
		// The target is not checked out, so no files change: it can only be moved forward.
		if _, err := h.git(ctx, root, "fetch", ".", "refs/heads/"+branch+":refs/heads/"+base); err != nil {
			at := "ブランチ " + cur
			if cur == "" {
				at = "特定のコミット"
			}
			return "", "", "", "", errors.New("リポジトリは今 " + at + " を開いていて、取り込み先の " + base + " には別の変更が入っています。" + base + " に切り替えてから取り込んでください")
		}
	} else if _, err := h.gitAll(ctx, root, "merge", "--ff-only", branch); err != nil {
		// Both sides moved: a merge commit is needed. Like the work commits it is not signed and runs no hooks.
		out, err := h.gitAll(ctx, root, "-c", "commit.gpgsign=false", "merge", "--no-ff", "--no-verify", "--no-edit", branch)
		if err != nil {
			conflicts, _ := h.git(ctx, root, "diff", "--name-only", "--diff-filter=U")
			if _, e := h.git(ctx, root, "rev-parse", "--verify", "--quiet", "MERGE_HEAD"); e == nil {
				h.git(ctx, root, "merge", "--abort")
			}
			switch {
			case conflicts != "":
				return "", "", "", "", failed(errors.New("元のブランチの変更と衝突しました：" + strings.Join(strings.Fields(conflicts), "、")))
			case strings.Contains(out, "would be overwritten"):
				return "", "", "", "", failed(errors.New("リポジトリに、取り込む変更と重なる未コミットの変更があります。コミットするか元に戻してから、もう一度取り込んでください"))
			}
			if i := strings.LastIndexByte(out, '\n'); i >= 0 {
				out = out[i+1:]
			}
			return "", "", "", "", failed(errors.New("git merge に失敗しました（" + out + "）"))
		}
	}
	if stash != "" {
		if _, err := h.git(ctx, root, "stash", "apply", stash); err != nil {
			// The edits and the merged work touch the same lines: keep the merged work, keep the edits in the stash.
			h.git(ctx, root, "reset", "-q", "HEAD", "--")
			h.git(ctx, root, append([]string{"checkout", "HEAD", "--"}, stashed...)...)
			note = "。未コミットの変更（" + strings.Join(stashed, "、") + "）は取り込んだ変更と重なっていて戻せなかったため、git stash（" + short(stash) + "）に残しています（git stash apply " + short(stash) + " で確認できます）"
		} else {
			dropStash(ctx, h, root, stash)
			note = "。未コミットの変更（" + strings.Join(stashed, "、") + "）は一時退避して、取り込み後に戻しました"
		}
	}
	to, _ = h.git(ctx, root, "rev-parse", "refs/heads/"+base)
	if to == from {
		from, to = "", "" // nothing came in: there is nothing to take back
	}
	h.git(ctx, root, "branch", "-D", branch) // a leftover branch would be harmless
	return base, from, to, note, nil
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// overlapping lists the files the branch changes that the repository also has uncommitted changes in
// (modified, or untracked and in the way).
func overlapping(ctx context.Context, h host, root, branch string) []string {
	theirs, err := h.git(ctx, root, "diff", "--name-only", "HEAD..."+branch)
	if err != nil || theirs == "" {
		return nil
	}
	dirty := map[string]bool{}
	for _, args := range [][]string{{"diff", "--name-only", "HEAD"}, {"ls-files", "--others", "--exclude-standard"}} {
		out, _ := h.git(ctx, root, args...)
		for _, f := range strings.Split(out, "\n") {
			if f = strings.TrimSpace(f); f != "" {
				dirty[f] = true
			}
		}
	}
	var files []string
	for _, f := range strings.Split(theirs, "\n") {
		if f = strings.TrimSpace(f); dirty[f] {
			files = append(files, f)
		}
	}
	return files
}

// stashFiles sets the uncommitted changes of the files aside and returns the stash's commit.
func stashFiles(ctx context.Context, h host, root string, files []string) (string, error) {
	tag := "kanbo-land-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if _, err := h.git(ctx, root, append([]string{"stash", "push", "-u", "-m", tag, "--"}, files...)...); err != nil {
		return "", err
	}
	list, _ := h.git(ctx, root, "stash", "list", "--format=%H %gs")
	for _, line := range strings.Split(list, "\n") {
		if sha, msg, ok := strings.Cut(strings.TrimSpace(line), " "); ok && strings.HasSuffix(msg, tag) {
			return sha, nil
		}
	}
	return "", errors.New("退避した変更が見つかりません")
}

// dropStash removes the stash entry with that commit, looking its current place up.
func dropStash(ctx context.Context, h host, root, sha string) {
	list, _ := h.git(ctx, root, "stash", "list", "--format=%H")
	for i, line := range strings.Split(list, "\n") {
		if strings.TrimSpace(line) == sha {
			h.git(ctx, root, "stash", "drop", "stash@{"+strconv.Itoa(i)+"}")
			return
		}
	}
}

// branchGroup is the steps of a task that committed to the same branch of the same repository.
type branchGroup struct {
	h                   host // where the repository is
	root, branch, envID string
	ids                 []string
}

func (e *Engine) branchGroups(ctx context.Context, taskID string) ([]branchGroup, error) {
	open, err := e.Store.OpenBranchSteps(ctx, taskID)
	if err != nil {
		return nil, err
	}
	var groups []branchGroup
	for _, st := range open {
		// The repository is where the step's environment is. An environment that was removed since leaves
		// this machine to look on.
		h := host{}
		if env, err := e.Store.GetEnvironment(ctx, st.EnvID); err == nil {
			h = hostOf(env)
		}
		root, err := h.git(ctx, st.Repo, "rev-parse", "--show-toplevel")
		if err != nil {
			root = "" // the repository is gone
		} else {
			root = h.clean(root)
		}
		found := false
		for i := range groups {
			if groups[i].h == h && groups[i].root == root && groups[i].branch == st.Branch {
				groups[i].ids, found = append(groups[i].ids, st.ID), true
			}
		}
		if !found {
			groups = append(groups, branchGroup{h, root, st.Branch, st.EnvID, []string{st.ID}})
		}
	}
	return groups, nil
}

// landTask takes in every work branch of the task that is still there. Without manual it is Kanbo doing so
// by itself, which the environment can switch off. What could not be taken in keeps its branch, with the
// reason noted on its steps; the first such reason is returned.
func (e *Engine) landTask(ctx context.Context, taskID string, manual bool) error {
	landMu.Lock()
	defer landMu.Unlock()
	groups, err := e.branchGroups(ctx, taskID)
	if err != nil {
		return err
	}
	if len(groups) == 0 && manual {
		return errors.New("取り込むブランチがありません")
	}
	var first error
	for _, g := range groups {
		if !manual {
			if env, err := e.Store.GetEnvironment(ctx, g.envID); err == nil && env.ManualMerge {
				if err := e.Store.SetLanding(ctx, taskID, g.ids, "", "実行環境「"+env.Name+"」は、自動では取り込まない設定です", ""); err != nil {
					return err
				}
				continue
			}
		}
		into, err := "", error(errGone)
		var from, to, mergeNote string
		if g.root != "" && hasBranch(ctx, g.h, g.root, g.branch) && !inUse(ctx, g.h, g.root, g.branch) {
			// The human taking in work that already failed its check is overriding it; every other time it is checked.
			if !(manual && e.checkAlreadyFailed(ctx, taskID, g)) {
				if why := e.beforeMerge(ctx, g); why != "" {
					if first == nil {
						first = errors.New(why)
					}
					if err := e.Store.SetLanding(ctx, taskID, g.ids, "", why, ""); err != nil {
						return err
					}
					continue
				}
			}
		}
		if g.root != "" {
			into, from, to, mergeNote, err = merge(ctx, g.h, g.root, g.branch, manual)
			if err == nil && to != "" {
				if err := e.Store.SetMergeRange(ctx, g.ids, into, from, to); err != nil {
					return err
				}
			}
		}
		switch {
		case err == nil:
			err = e.Store.SetLanding(ctx, taskID, g.ids, store.LandMerged, into+" に取り込みました"+mergeNote+e.afterMergeAndPush(ctx, g, into, to), "変更を取り込みました："+into+" ← "+g.branch)
		case errors.Is(err, errGone):
			err = e.Store.SetLanding(ctx, taskID, g.ids, store.LandGone, errGone.Error(), "")
		default:
			if first == nil {
				first = err
			}
			err = e.Store.SetLanding(ctx, taskID, g.ids, "", err.Error(), "")
		}
		if err != nil {
			return err
		}
	}
	return first
}

// afterMerge runs the command the environment has for this repository, now that the work is in, and says
// in words how that went. A failing command does not undo the merge.
func (e *Engine) afterMerge(ctx context.Context, g branchGroup, into string) string {
	env, err := e.Store.GetEnvironment(ctx, g.envID)
	if err != nil {
		return ""
	}
	h := g.h
	command := ""
	for _, c := range env.AfterMerge {
		if h.under(ctx, g.root, []string{c.Repo}) {
			command = c.Command
			break
		}
	}
	if command == "" {
		return ""
	}
	// The command is about the files in the folder: they changed only if the branch is the one checked out.
	if cur, _ := h.git(ctx, g.root, "symbolic-ref", "--quiet", "--short", "HEAD"); cur != into {
		return "。取り込み後のコマンドは実行していません（リポジトリは別のブランチを開いています）"
	}
	output, code := h.runCommand(ctx, g.root, command, "KANBO_URL="+e.BaseURL)
	if code != 0 {
		slog.Warn("command after merge failed", "repo", g.root, "exit", code, "output", output)
		return "。取り込み後のコマンド（" + command + "）は失敗しました（終了コード " + strconv.Itoa(code) + "）：" + lastLines(output, 8)
	}
	return "。取り込み後のコマンド（" + command + "）を実行しました"
}

// Land is the human asking for the task's finished work to be taken in.
func (e *Engine) Land(ctx context.Context, taskID string) error {
	defer e.OnChange()
	return e.landTask(ctx, taskID, true)
}

// Discard is the human throwing the task's unmerged work away: its branches are deleted.
func (e *Engine) Discard(ctx context.Context, taskID string) error {
	landMu.Lock()
	defer landMu.Unlock()
	defer e.OnChange()
	groups, err := e.branchGroups(ctx, taskID)
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		return errors.New("捨てるブランチがありません")
	}
	for _, g := range groups {
		landed, note, activity := store.LandDiscarded, "変更を捨てました", "変更を捨てました："+g.branch
		if g.root == "" || !hasBranch(ctx, g.h, g.root, g.branch) {
			landed, note, activity = store.LandGone, errGone.Error(), ""
		} else if inUse(ctx, g.h, g.root, g.branch) {
			return errors.New("このブランチでは、まだステップが作業中です")
		} else if _, err := g.h.git(ctx, g.root, "branch", "-D", g.branch); err != nil {
			return err
		}
		if err := e.Store.SetLanding(ctx, taskID, g.ids, landed, note, activity); err != nil {
			return err
		}
	}
	return nil
}

// landFinished is called when all parts of a round are over, before the answer is written. It takes the
// round's work in when every part succeeded, and says in words what became of the work either way, so the
// answer can tell the human. It can be repeated: what is already settled is only reported again.
func (e *Engine) landFinished(ctx context.Context, taskID string, steps []store.Step) (string, error) {
	open, err := e.Store.OpenBranchSteps(ctx, taskID)
	if err != nil {
		return "", err
	}
	if len(open) > 0 {
		failed := false
		for _, st := range steps {
			failed = failed || st.Kind == store.StepPart && st.State != store.StepDone
		}
		if failed {
			ids := []string{}
			for _, st := range open {
				ids = append(ids, st.ID)
			}
			err = e.Store.SetLanding(ctx, taskID, ids, "", "うまくいかなかったステップがあるため、自動では取り込んでいません", "")
		} else if err = e.landTask(ctx, taskID, false); err != nil && ctx.Err() == nil {
			err = nil // not taken in; the reason is on the steps
		}
		if err != nil {
			return "", err
		}
	}
	if steps, err = e.Store.ListSteps(ctx, taskID); err != nil {
		return "", err
	}
	var lines []string
	seen := map[string]bool{}
	for _, st := range steps {
		if st.Branch == "" || seen[st.Branch+"\n"+st.LandNote] {
			continue
		}
		seen[st.Branch+"\n"+st.LandNote] = true
		line := "作業用ブランチ " + st.Branch + "：" + st.LandNote
		if st.Landed == "" {
			line += "。変更はブランチに残っています。ユーザーは Kanbo の画面で「取り込む」か「捨てる」を選べます"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), nil
}

// checkFailed starts the note of a work branch that failed its check before merging.
const checkFailed = "取り込み前の検査に失敗したため、取り込んでいません"

// beforeMerge runs the environment's checks for this repository on a checkout of the work branch, before
// it is taken in. It returns "" when the work may go in (no check, or all passed), else why not.
func (e *Engine) beforeMerge(ctx context.Context, g branchGroup) string {
	env, err := e.Store.GetEnvironment(ctx, g.envID)
	if err != nil || e.WorkRoot == "" {
		return ""
	}
	h := g.h
	var commands []string
	for _, c := range env.BeforeMerge {
		if h.under(ctx, g.root, []string{c.Repo}) {
			commands = append(commands, c.Command)
		}
	}
	if len(commands) == 0 {
		return ""
	}
	wt, err := h.workDir(ctx, e.WorkRoot, "check_"+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err != nil {
		return checkFailed + "（検査用のフォルダを用意できませんでした：" + err.Error() + "）"
	}
	h.removeAll(ctx, wt)
	if _, err := h.git(ctx, g.root, "worktree", "add", "--detach", wt, g.branch); err != nil {
		return checkFailed + "（検査用のフォルダを用意できませんでした：" + err.Error() + "）"
	}
	defer func() {
		h.git(ctx, g.root, "worktree", "remove", "--force", wt)
		h.removeAll(ctx, wt)
		h.git(ctx, g.root, "worktree", "prune")
	}()
	for _, command := range commands {
		output, code := h.runCommand(ctx, wt, command, "KANBO_URL="+e.BaseURL)
		if code != 0 {
			slog.Warn("check before merge failed", "repo", g.root, "branch", g.branch, "exit", code, "output", output)
			return checkFailed + "。コマンド（" + command + "）が失敗しました（終了コード " + strconv.Itoa(code) + "）：" + lastLines(output, 8)
		}
	}
	return ""
}

// checkAlreadyFailed reports whether the group's work was held back by its check, so that the human's
// "take it in" is a decision to go ahead anyway.
func (e *Engine) checkAlreadyFailed(ctx context.Context, taskID string, g branchGroup) bool {
	steps, err := e.Store.ListSteps(ctx, taskID)
	if err != nil {
		return false
	}
	for _, st := range steps {
		for _, id := range g.ids {
			if st.ID == id && strings.HasPrefix(st.LandNote, checkFailed) {
				return true
			}
		}
	}
	return false
}

// revertMerge adds a commit to the branch the work went into that undoes it. Whenever that cannot be done
// cleanly (the branch is not open, uncommitted changes, a conflict with later work) nothing is changed.
func revertMerge(ctx context.Context, h host, root string, m store.MergedRange) error {
	cur, _ := h.git(ctx, root, "symbolic-ref", "--quiet", "--short", "HEAD")
	if cur != m.Into {
		return errors.New("取り消すには、リポジトリで " + m.Into + " を開いている必要があります")
	}
	if status, err := h.git(ctx, root, "status", "--porcelain", "--untracked-files=no"); err != nil {
		return err
	} else if status != "" {
		return errors.New("リポジトリに未コミットの変更があるため、取り消せません")
	}
	if _, err := h.git(ctx, root, "merge-base", "--is-ancestor", m.To, "HEAD"); err != nil {
		return errors.New("取り込んだ変更が " + m.Into + " の履歴に見つかりません（履歴が書き換えられた可能性があります）")
	}
	orig, err := h.git(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	parents, _ := h.git(ctx, root, "rev-list", "--parents", "-n", "1", m.To)
	args := []string{"revert", "--no-commit"}
	if f := strings.Fields(parents); len(f) == 3 && f[1] == m.From {
		args = append(args, "-m", "1", m.To) // a merge commit: undo what the second parent brought
	} else {
		args = append(args, m.From+".."+m.To)
	}
	out, err := h.gitAll(ctx, root, append([]string{"-c", "commit.gpgsign=false"}, args...)...)
	if err == nil {
		out, err = h.gitAll(ctx, root, "-c", "commit.gpgsign=false", "commit", "--no-verify", "-q", "-m", "Revert "+m.Branch+"（Kanbo が取り込んだ変更の取り消し）")
	}
	if err != nil {
		conflicts, _ := h.git(ctx, root, "diff", "--name-only", "--diff-filter=U")
		h.git(ctx, root, "revert", "--abort")
		h.git(ctx, root, "reset", "--hard", orig) // the tree was clean: this only drops what the revert left
		switch {
		case conflicts != "":
			return errors.New("あとの変更と衝突しました：" + strings.Join(strings.Fields(conflicts), "、"))
		case strings.Contains(out, "nothing to commit") || strings.Contains(out, "empty"):
			return errors.New("取り消す内容がありません（すでにあとの変更で打ち消されています）")
		}
		if i := strings.LastIndexByte(out, '\n'); i >= 0 {
			out = out[i+1:]
		}
		return errors.New("git revert に失敗しました（" + out + "）")
	}
	return nil
}

// Revert is the human taking back what the task's work changed in the repository, by a new commit that
// undoes it. When it cannot be done, the reason is returned and nothing is changed.
func (e *Engine) Revert(ctx context.Context, taskID string) error {
	landMu.Lock()
	defer landMu.Unlock()
	defer e.OnChange()
	merged, err := e.Store.MergedRanges(ctx, taskID)
	if err != nil {
		return err
	}
	if len(merged) == 0 {
		return errors.New("取り消せる、取り込み済みの変更がありません")
	}
	var first error
	// Latest first: a later merge may build on an earlier one.
	for i := len(merged) - 1; i >= 0; i-- {
		m := merged[i]
		h := host{}
		if env, err := e.Store.GetEnvironment(ctx, m.EnvID); err == nil {
			h = hostOf(env)
		}
		root, err := h.git(ctx, m.Repo, "rev-parse", "--show-toplevel")
		if err != nil {
			err = errors.New("リポジトリが見つかりません")
		} else {
			root = h.clean(root)
			err = revertMerge(ctx, h, root, m)
		}
		if err != nil {
			if first == nil {
				first = err
			}
			break
		}
		g := branchGroup{h, root, m.Branch, m.EnvID, m.StepIDs}
		note := m.Into + " への取り込みを取り消しました" + e.afterMerge(ctx, g, m.Into)
		if err := e.Store.SetLanding(ctx, taskID, m.StepIDs, store.LandReverted, note, "取り込んだ変更を取り消しました："+m.Into+" ← "+m.Branch); err != nil {
			return err
		}
	}
	return first
}

// afterMergeAndPush runs the after-merge command, then pushes the branch the work went into when the
// environment has this repository on both its push list and its release list. The push is skipped when the
// command failed, so what is built is what goes out. It is never forced; a push that fails (login, the remote
// moved on) leaves the merge as it is and says so.
func (e *Engine) afterMergeAndPush(ctx context.Context, g branchGroup, into, to string) string {
	note := e.afterMerge(ctx, g, into)
	env, err := e.Store.GetEnvironment(ctx, g.envID)
	if err != nil || to == "" || into == "" || !g.h.under(ctx, g.root, env.ReleasePushRepos) || !g.h.under(ctx, g.root, env.PushRepos) {
		return note
	}
	if strings.Contains(note, "は失敗しました（終了コード") {
		return note + "。取り込み後のコマンドが失敗したため、" + into + " は push していません"
	}
	pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if _, err := g.h.git(pctx, g.root, "push", "origin", "refs/heads/"+into+":refs/heads/"+into); err != nil {
		slog.Warn("push after merge failed", "repo", g.root, "branch", into, "err", err)
		return note + "。" + into + " の push はできませんでした（" + err.Error() + "）。取り込みはそのままです。手作業で push してください"
	}
	return note + "。" + into + " を origin に push しました"
}
