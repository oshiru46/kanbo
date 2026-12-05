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
	errGone = errors.New("ブランチはもうありません（手作業でマージしたか、削除されています）")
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
// goes into whatever the repository has checked out. stale names the files of the checkout that could not be
// brought up to date because the human has uncommitted changes to them; the merge itself is done.
func merge(ctx context.Context, h host, root, branch string, manual bool) (into, from, to string, stale []string, err error) {
	if !hasBranch(ctx, h, root, branch) {
		return "", "", "", nil, errGone
	}
	if inUse(ctx, h, root, branch) {
		return "", "", "", nil, errors.New("このブランチでは、まだステップが作業中です")
	}
	base, _ := h.git(ctx, root, "config", "--get", "branch."+branch+"."+baseKey)
	cur, _ := h.git(ctx, root, "symbolic-ref", "--quiet", "--short", "HEAD")
	if base == "" {
		if !manual || cur == "" {
			return "", "", "", nil, errors.New("マージ先のブランチが分かりません")
		}
		base = cur
	}
	if !hasBranch(ctx, h, root, base) {
		return "", "", "", nil, errors.New("マージ先のブランチ " + base + " がもうありません")
	}
	from, _ = h.git(ctx, root, "rev-parse", "refs/heads/"+base)
	result, err := mergeCommit(ctx, h, root, from, branch)
	if err != nil {
		return "", "", "", nil, err
	}
	switch at := checkedOutAt(ctx, h, root, base); {
	case at == "":
		// The target is not checked out anywhere, so no files change: only the branch moves.
		if _, err := h.git(ctx, root, "update-ref", "-m", "kanbo: merge "+branch, "refs/heads/"+base, result, from); err != nil {
			return "", "", "", nil, errors.New("マージ先の " + base + " が、マージの途中で別の変更を受けました。もう一度マージしてください")
		}
	case h.sameDir(at, root):
		if stale, err = advanceCheckedOut(ctx, h, root, base, from, result, branch); err != nil {
			return "", "", "", nil, err
		}
	default:
		// The target is checked out in another worktree (Kanbo's own home for it, see home.go): git moves
		// the branch and the files there together, or refuses and changes nothing.
		if out, err := h.gitAll(ctx, at, "merge", "--ff-only", "--no-verify", result); err != nil {
			return "", "", "", nil, errors.New("マージ先の " + base + " を開いている作業場所（" + at + "）を更新できませんでした（" + lastLines(out, 1) + "）。そこに未コミットの変更がないか確かめてください")
		}
	}
	to, _ = h.git(ctx, root, "rev-parse", "refs/heads/"+base)
	if to == from {
		from, to = "", "" // nothing came in: there is nothing to take back
	}
	h.git(ctx, root, "branch", "-D", branch) // a leftover branch would be harmless
	return base, from, to, stale, nil
}

// mergeCommit makes the commit that is the result of merging the branch into from, without touching any
// file or ref. When from is already part of the branch, that is the branch itself (fast-forward). A conflict
// between the two sides is returned as an error naming the files.
func mergeCommit(ctx context.Context, h host, root, from, branch string) (string, error) {
	if _, err := h.git(ctx, root, "merge-base", "--is-ancestor", from, "refs/heads/"+branch); err == nil {
		return h.git(ctx, root, "rev-parse", "refs/heads/"+branch)
	}
	if _, err := h.git(ctx, root, "merge-base", "--is-ancestor", "refs/heads/"+branch, from); err == nil {
		return from, nil // nothing new in the branch
	}
	out, err := h.gitAll(ctx, root, "merge-tree", "--write-tree", "--name-only", "--no-messages", from, "refs/heads/"+branch)
	lines := strings.Split(out, "\n")
	if err != nil {
		var files []string
		for _, l := range lines[1:] {
			if l = strings.TrimSpace(l); l != "" {
				files = append(files, l)
			}
		}
		if len(files) > 0 {
			return "", errors.New("元のブランチの変更と衝突しました：" + strings.Join(files, "、"))
		}
		return "", errors.New("git merge-tree に失敗しました（" + lines[len(lines)-1] + "）")
	}
	tree := strings.TrimSpace(lines[0])
	// commit-tree does not look at commit.gpgsign by itself: where the user has commits signed, so is this one.
	args := []string{"commit-tree", tree, "-p", from, "-p", "refs/heads/" + branch, "-m", "Merge branch '" + branch + "'"}
	if sign, _ := h.git(ctx, root, "config", "--get", "--type=bool", "commit.gpgsign"); sign == "true" {
		args = append(args, "-S")
	}
	return h.git(ctx, root, args...)
}

// advanceCheckedOut moves the checked-out branch from old to result and brings the files along: those the
// human has not touched are updated; the ones with uncommitted changes of the human's are left exactly as they
// are (the index follows the new commit, so the human's file shows as a change on top of it) and returned.
func advanceCheckedOut(ctx context.Context, h host, root, base, old, result, branch string) ([]string, error) {
	var changed []string
	if old != result {
		out, err := h.git(ctx, root, "diff", "--name-only", "--no-renames", old, result)
		if err != nil {
			return nil, err
		}
		changed = strings.Split(strings.ReplaceAll(out, "\r", ""), "\n")
	}
	dirty := map[string]bool{}
	for _, args := range [][]string{
		{"diff", "--name-only", "--no-renames", "HEAD"}, // staged and unstaged changes
		{"ls-files", "--others", "--exclude-standard"},  // files git does not know yet
	} {
		out, err := h.git(ctx, root, args...)
		if err != nil {
			return nil, err
		}
		for _, l := range strings.Split(out, "\n") {
			dirty[strings.TrimSpace(l)] = true
		}
	}
	var clean, stale []string
	for _, f := range changed {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		if dirty[f] {
			stale = append(stale, f)
		} else {
			clean = append(clean, f)
		}
	}
	if _, err := h.git(ctx, root, "update-ref", "-m", "kanbo: merge "+branch, "refs/heads/"+base, result, old); err != nil {
		return nil, errors.New("マージ先の " + base + " が、マージの途中で別の変更を受けました。もう一度マージしてください")
	}
	fail := func(err error) ([]string, error) {
		return stale, errors.New("マージ自体は済みましたが、ファイルの更新に失敗しました（" + err.Error() + "）。git status で確かめてください")
	}
	// Files that are still the old commit's get the new commit's content (or are removed), index and all.
	if len(clean) > 0 {
		var there, gone []string
		for _, f := range clean {
			if _, err := h.git(ctx, root, "cat-file", "-e", result+":"+f); err == nil {
				there = append(there, f)
			} else {
				gone = append(gone, f)
			}
		}
		if len(there) > 0 {
			if _, err := h.git(ctx, root, append([]string{"checkout", result, "--"}, there...)...); err != nil {
				return fail(err)
			}
		}
		if len(gone) > 0 {
			if _, err := h.git(ctx, root, append([]string{"rm", "-q", "-f", "--ignore-unmatch", "--"}, gone...)...); err != nil {
				return fail(err)
			}
		}
	}
	if len(stale) > 0 {
		// Only the index follows; the human's files stay as they are.
		if _, err := h.git(ctx, root, append([]string{"reset", "-q", result, "--"}, stale...)...); err != nil {
			return fail(err)
		}
	}
	return stale, nil
}

// staleNote tells the human which files of the checkout were left alone, and what to do about it.
func staleNote(stale []string) string {
	if len(stale) == 0 {
		return ""
	}
	return "。未コミットの変更と重なるため、次のファイルは更新していません（変更は消していません）：" + strings.Join(stale, "、") +
		"。変更をコミットまたは退避してから、git checkout HEAD -- <ファイル> でマージ後の内容にし、必要なら変更を戻してください"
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
		return errors.New("マージするブランチがありません")
	}
	var first error
	for _, g := range groups {
		into, err := "", error(errGone)
		var from, to string
		var stale []string
		checked := false
		if g.root != "" && hasBranch(ctx, g.h, g.root, g.branch) && !inUse(ctx, g.h, g.root, g.branch) {
			// The checks run as soon as the work is finished, before anyone presses the merge button: a
			// recorded pass for this very commit is trusted, so the button merges at once. The human taking in
			// work that already failed its check is overriding it.
			head, _ := g.h.git(ctx, g.root, "rev-parse", "refs/heads/"+g.branch)
			if done, _ := e.Store.CheckedHead(ctx, g.ids); done != "" && done == head {
				checked = true
			} else if !(manual && e.checkAlreadyFailed(ctx, taskID, g)) {
				why, ran := e.beforeMerge(ctx, g)
				if why != "" {
					if first == nil {
						first = errors.New(why)
					}
					if err := e.Store.SetLanding(ctx, taskID, g.ids, "", why, ""); err != nil {
						return err
					}
					continue
				}
				if err := e.Store.SetChecked(ctx, g.ids, head); err != nil {
					return err
				}
				checked = ran
			}
		}
		if !manual {
			if env, err := e.Store.GetEnvironment(ctx, g.envID); err == nil && env.ManualMerge {
				note := "実行環境「" + env.Name + "」は、自動ではマージしない設定です"
				if checked {
					note += "（マージ前の検査は済んでいます。マージボタンですぐ取り込めます）"
				}
				if err := e.Store.SetLanding(ctx, taskID, g.ids, "", note, ""); err != nil {
					return err
				}
				continue
			}
		}
		if g.root != "" {
			into, from, to, stale, err = merge(ctx, g.h, g.root, g.branch, manual)
			if err == nil && to != "" {
				if err := e.Store.SetMergeRange(ctx, g.ids, into, from, to); err != nil {
					return err
				}
			}
		}
		switch {
		case err == nil:
			err = e.Store.SetLanding(ctx, taskID, g.ids, store.LandMerged, into+" にマージしました"+e.afterMergeUnlessStale(ctx, g, into, to, stale), "変更をマージしました："+into+" ← "+g.branch)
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
	// The command is about the files in a folder: the one that has the branch checked out, which is the
	// repository's own folder or Kanbo's home for the branch.
	dir := checkedOutAt(ctx, h, g.root, into)
	if dir == "" {
		return "。マージ後のコマンドは実行していません（" + into + " を開いているフォルダがありません）"
	}
	output, code := h.runCommand(ctx, dir, command, "KANBO_URL="+e.BaseURL)
	if code != 0 {
		slog.Warn("command after merge failed", "repo", g.root, "exit", code, "output", output)
		return "。マージ後のコマンド（" + command + "）は失敗しました（終了コード " + strconv.Itoa(code) + "）：" + lastLines(output, 8)
	}
	return "。マージ後のコマンド（" + command + "）を実行しました"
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
		// A round that settles a conflict was asked for by the human, together with taking the work in:
		// that holds also where the environment leaves taking in to the human.
		failed, asked, why := false, false, "うまくいかなかったステップがあるため、自動ではマージしていません"
		for _, st := range steps {
			failed = failed || st.Kind == store.StepPart && st.State != store.StepDone
			if asked = asked || st.Action == store.ActionResolve; st.Action == store.ActionResolve && st.State != store.StepDone {
				why = "元のブランチの変更と衝突しました。衝突の解消はうまくいきませんでした：" + st.Error
			}
		}
		if failed {
			ids := []string{}
			for _, st := range open {
				ids = append(ids, st.ID)
			}
			err = e.Store.SetLanding(ctx, taskID, ids, "", why, "")
		} else if err = e.landTask(ctx, taskID, asked); err != nil && ctx.Err() == nil {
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
			line += openBranchHint
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), nil
}

// openBranchHint ends the note of a work branch that is still waiting. It says where the buttons are (the
// list's "マージ待ちの変更" and the task's own screen) and not that they are always there: once the
// branch is settled they go.
const openBranchHint = "。変更はブランチに残っています。タスクの画面と一覧の「マージ待ちの変更」に、マージするか捨てるかのボタンが出ます（すでに処理済みなら出ません。その理由は各ステップの「変更」の欄にあります）"

// checkFailed starts the note of a work branch that failed its check before merging.
const checkFailed = "マージ前の検査に失敗したため、マージしていません"

// beforeMerge runs the environment's checks for this repository on a checkout of the work branch, before
// it is taken in. landTask calls it as soon as the work is finished, not when the merge button is pressed.
// It returns "" when the work may go in (no check, or all passed), else why not; ran says there was a check.
func (e *Engine) beforeMerge(ctx context.Context, g branchGroup) (string, bool) {
	env, err := e.Store.GetEnvironment(ctx, g.envID)
	if err != nil || e.WorkRoot == "" {
		return "", false
	}
	h := g.h
	var commands []string
	for _, c := range env.BeforeMerge {
		if h.under(ctx, g.root, []string{c.Repo}) {
			commands = append(commands, c.Command)
		}
	}
	if len(commands) == 0 {
		return "", false
	}
	wt, err := h.workDir(ctx, e.WorkRoot, "check_"+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err != nil {
		return checkFailed + "（検査用のフォルダを用意できませんでした：" + err.Error() + "）", true
	}
	h.removeAll(ctx, wt)
	if _, err := h.git(ctx, g.root, "worktree", "add", "--detach", wt, g.branch); err != nil {
		return checkFailed + "（検査用のフォルダを用意できませんでした：" + err.Error() + "）", true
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
			return checkFailed + "。コマンド（" + command + "）が失敗しました（終了コード " + strconv.Itoa(code) + "）：" + lastLines(output, 8), true
		}
	}
	return "", true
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
// cleanly (the branch is open nowhere, uncommitted changes, a conflict with later work) nothing is changed.
// It works in the folder that has the branch checked out: the repository's own, or Kanbo's home for it.
func revertMerge(ctx context.Context, h host, root string, m store.MergedRange) error {
	dir := checkedOutAt(ctx, h, root, m.Into)
	if dir == "" {
		return errors.New("取り消すには、" + m.Into + " をどこかのフォルダで開いている必要があります")
	}
	if status, err := h.git(ctx, dir, "status", "--porcelain", "--untracked-files=no"); err != nil {
		return err
	} else if status != "" {
		return errors.New("リポジトリに未コミットの変更があるため、取り消せません")
	}
	if _, err := h.git(ctx, dir, "merge-base", "--is-ancestor", m.To, "HEAD"); err != nil {
		return errors.New("マージした変更が " + m.Into + " の履歴に見つかりません（履歴が書き換えられた可能性があります）")
	}
	orig, err := h.git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	parents, _ := h.git(ctx, dir, "rev-list", "--parents", "-n", "1", m.To)
	args := []string{"revert", "--no-commit"}
	if f := strings.Fields(parents); len(f) == 3 && f[1] == m.From {
		args = append(args, "-m", "1", m.To) // a merge commit: undo what the second parent brought
	} else {
		args = append(args, m.From+".."+m.To)
	}
	out, err := h.gitAll(ctx, dir, args...)
	if err == nil {
		out, err = h.gitAll(ctx, dir, "commit", "--no-verify", "-q", "-m", "Revert "+m.Branch+"（Kanbo がマージした変更の取り消し）")
	}
	if err != nil {
		conflicts, _ := h.git(ctx, dir, "diff", "--name-only", "--diff-filter=U")
		h.git(ctx, dir, "revert", "--abort")
		h.git(ctx, dir, "reset", "--hard", orig) // the tree was clean: this only drops what the revert left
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
		return errors.New("取り消せる、マージ済みの変更がありません")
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
		note := m.Into + " へのマージを取り消しました" + e.afterMerge(ctx, g, m.Into)
		if err := e.Store.SetLanding(ctx, taskID, m.StepIDs, store.LandReverted, note, "マージした変更を取り消しました："+m.Into+" ← "+m.Branch); err != nil {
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
		return note + "。マージ後のコマンドが失敗したため、" + into + " は push していません"
	}
	pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if _, err := g.h.git(pctx, g.root, "push", "origin", "refs/heads/"+into+":refs/heads/"+into); err != nil {
		slog.Warn("push after merge failed", "repo", g.root, "branch", into, "err", err)
		return note + "。" + into + " の push はできませんでした（" + err.Error() + "）。マージはそのままです。手作業で push してください"
	}
	return note + "。" + into + " を origin に push しました"
}

// afterMergeUnlessStale is afterMergeAndPush, except that when some files of the checkout could not be updated
// the command and the push are left out: they would work on files that are not the merged ones.
func (e *Engine) afterMergeUnlessStale(ctx context.Context, g branchGroup, into, to string, stale []string) string {
	if len(stale) > 0 {
		return staleNote(stale) + "。ファイルが最新でないため、マージ後のコマンドと push は実行していません"
	}
	return e.afterMergeAndPush(ctx, g, into, to)
}
