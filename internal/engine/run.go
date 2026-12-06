package engine

import (
	"context"
	_ "embed"
	"errors"
	"log/slog"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

// Running a coding step for real: the agent works in a git worktree of the repository, on a work branch of
// its own, and Kanbo commits what it changed there. The user's own checkout is not touched while the agent
// works; the branch is taken in once the task's parts are done (see land.go).

//go:embed prompts/code.md
var codePrompt string

// How much of a step's diff is kept for the screen.
const maxDiff = 60000

// How much longer a run in herdr may take than a headless one: the agent may stop at a question there and
// wait for the human to answer it.
const herdrWait = 40 * time.Minute

// The herdr work folders in use, so that two steps never share one.
var herdrDirs sync.Map

// runTarget is where and how a coding step really runs.
type runTarget struct {
	env   store.Environment
	h     host   // where the repository is: this machine or a WSL distribution
	root  string // top level of the repository
	agent string
}

// target decides whether a coding step can really run. When it cannot, why says what is missing and the
// step is answered in writing instead, as before.
func (e *Engine) target(ctx context.Context, repo, envID, agent string) (t runTarget, why string) {
	switch {
	case e.Coder == nil || e.WorkRoot == "":
		return t, "この Kanbo では実行が有効になっていません"
	case repo == "":
		return t, "作業するリポジトリの場所が分かりません"
	case envID == "":
		return t, "実行環境が決まっていません"
	}
	env, err := e.Store.GetEnvironment(ctx, envID)
	switch {
	case err != nil:
		return t, "実行環境が見つかりません"
	case !env.Enabled:
		return t, "実行環境「" + env.Name + "」は無効になっています"
	}
	h := e.hostOf(env)
	if !h.local() && !strings.HasPrefix(repo, "/") {
		return t, "実行環境「" + env.Name + "」は WSL またはリモートなので、リポジトリの場所はその中のパス（/ で始まる）で指定します"
	}
	if !h.under(ctx, repo, env.Workdirs) {
		return t, "リポジトリの場所が、実行環境「" + env.Name + "」の作業してよいフォルダの外です"
	}
	if agent == "" {
		agent = env.Agent
	}
	if agent == "" {
		agent = e.agent(ctx, store.SettingWorkAgent, e.WorkModel)
	}
	if !e.Coder.CanCode(agent) {
		return t, "エージェント「" + agent + "」はファイルの変更にまだ対応していません（対応しているのは Claude です）"
	}
	if !h.isDir(ctx, repo) {
		if !h.local() {
			return t, "リポジトリの場所が実行環境「" + env.Name + "」の中に見つかりません"
		}
		return t, "リポジトリの場所がこのPCに見つかりません"
	}
	root, err := h.git(ctx, repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return t, "その場所は git のリポジトリではありません"
	}
	if !h.under(ctx, root, env.Workdirs) {
		return t, "リポジトリ全体が、実行環境「" + env.Name + "」の作業してよいフォルダの外にあります"
	}
	// From here on, git there (and the agent) see the repository's settings with Kanbo's own for it on top.
	h = e.forRepo(ctx, h, envID, repo, h.clean(root))
	return runTarget{env: env, h: h, root: h.clean(root), agent: agent}, ""
}

// run lets the agent work on the step in a worktree and records the outcome on the step.
// Problems with the repository fail the step with a readable reason; only a failed agent call is returned
// as an error, so that the job is retried.
// autoOps lets the commands the agent asks for through without waiting for the human.
func (e *Engine) run(ctx context.Context, st store.Step, t runTarget, input any, autoOps bool) error {
	// The cleanup must happen even when Kanbo is shutting down.
	bg := context.WithoutCancel(ctx)
	// The human can stop the step: that cancels the work below, but not the cleanup, which uses bg.
	ctx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	stop := &stopper{cancel: cancelRun}
	e.stops.Store(st.ID, stop)
	defer e.stops.Delete(st.ID)
	fail := func(msg string) error {
		_, err := e.Store.FinishStep(bg, st.ID, store.StepFailed, "", msg)
		return err
	}
	// The commands this step asked for earlier, some of them allowed by now and run below.
	ops, err := e.Store.ListStepOps(ctx, st.ID)
	if err != nil {
		return err
	}
	// What happens during the run is kept as a log the human can follow while it is going.
	say := func(line string) {
		if err := e.Store.AppendStepLog(bg, st.ID, line); err != nil {
			slog.Warn("step log", "err", err)
		}
		e.OnChange()
	}
	h, limit := t.h, e.stepLimit(t.env)
	minutes := strconv.Itoa(int(limit / time.Minute))
	// Where the environment asks for it and herdr is up, the agent works in a herdr workspace the human can
	// watch, and may have to wait there for the human's answer. Otherwise it runs headless, as always.
	var inHerdr *llm.HerdrRun
	if t.env.Herdr {
		switch installed, running, _ := e.herdrStatus(ctx, h.distro); {
		case running:
			inHerdr = &llm.HerdrRun{Label: "Kanbo: " + truncate(st.Title, 40), Blocked: func(what string) {
				e.notify("Kanbo：herdr で入力待ちです", st.Title+"："+what)
			}}
			limit += herdrWait
		case installed:
			say("herdr が起動していないため、画面なしで実行します。herdr を起動しておくと、次からは herdr で実行します")
		default:
			say("herdr が見つからないため、画面なしで実行します")
		}
	}
	if inHerdr != nil && h.gitConfig != "" {
		say("herdr で動くエージェントには、Kanbo の git 設定（プロジェクトのリポジトリの設定）は渡りません。Kanbo 自身のコミットには使います")
	}
	lease := limit + 2*time.Minute
	for _, o := range ops {
		if o.State == store.OpAllowed {
			lease += opTimeout
		}
	}
	if err := e.Store.ExtendStepJob(ctx, st.ID, e.Now().Add(lease)); err != nil {
		return err
	}
	// One work branch per task: its steps never run at once (they share the repository as a resource), so
	// each one builds on what the earlier ones committed.
	branch := "kanbo/" + st.TaskID
	wt, err := h.workDir(ctx, e.WorkRoot, st.ID)
	if inHerdr != nil {
		// An interactive agent asks whether it may trust a folder it has not seen. One folder per
		// repository, used again for every step, means the human answers that once per repository.
		if wt, err = h.herdrDir(ctx, e.WorkRoot, t.root); err == nil {
			if _, busy := herdrDirs.LoadOrStore(h.distro+"\n"+wt, true); busy {
				return errors.New("another step is working in this repository's herdr folder") // tried again later
			}
			defer herdrDirs.Delete(h.distro + "\n" + wt)
		}
	}
	if err != nil {
		return fail("作業用のフォルダを用意できませんでした（" + err.Error() + "）")
	}
	_, verr := h.git(ctx, t.root, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	existed := verr == nil
	h.removeAll(ctx, wt) // left behind by an attempt that was cut short
	h.git(ctx, t.root, "worktree", "prune")
	if existed {
		if why := reclaimKept(ctx, h, t.root, branch, wt); why != "" {
			return fail(why)
		}
	}
	// Where the work starts, and so where it goes when it is done: what the repository has checked out, or
	// the branch the environment keeps a home for (see home.go).
	start, base := "HEAD", homeBranch(ctx, h, t.env, t.root)
	if base != "" && !existed {
		if _, err := ensureHome(ctx, h, e.WorkRoot, t.root, base); err != nil {
			return fail(err.Error())
		}
		start = "refs/heads/" + base
	}
	add := []string{"worktree", "add", "-b", branch, wt, start}
	if existed {
		add = []string{"worktree", "add", wt, branch}
	}
	say("作業用フォルダを用意します（ブランチ " + branch + "）")
	if _, err := h.git(ctx, t.root, add...); err != nil {
		return fail("作業用のフォルダを用意できませんでした（" + err.Error() + "）")
	}
	if !existed {
		// Remember where the work started: that is where it is taken in when it is done.
		if base == "" {
			base, _ = h.git(ctx, t.root, "symbolic-ref", "--quiet", "--short", "HEAD")
		}
		if base != "" {
			h.git(ctx, t.root, "config", "branch."+branch+"."+baseKey, base)
		}
	}
	before, err := h.git(ctx, wt, "rev-parse", "HEAD")
	keep := false // keep the worktree: it holds changes that could not be committed
	// kept is where changes that could not be committed stay. The herdr folder is used again by the next
	// step in the repository, so there they are moved aside first.
	kept := func() string {
		if inHerdr == nil {
			return wt
		}
		aside := wt + "-" + st.ID
		if _, err := h.git(bg, t.root, "worktree", "move", wt, aside); err != nil {
			return wt
		}
		return aside
	}
	defer func() {
		if keep {
			return
		}
		if _, err := h.git(bg, t.root, "worktree", "remove", "--force", wt); err != nil {
			slog.Warn("remove worktree", "dir", wt, "err", err)
		}
		h.removeAll(bg, wt)
		if after, err := h.git(bg, t.root, "rev-parse", "refs/heads/"+branch); !existed && err == nil && after == before {
			h.git(bg, t.root, "branch", "-D", branch) // nothing was committed: do not leave an empty branch
		}
	}()
	if err != nil {
		return fail("作業用のフォルダを確認できませんでした（" + err.Error() + "）")
	}

	// Without a name and an address git refuses to commit. Say so now, before the agent's work is spent.
	if _, err := h.git(ctx, wt, "var", "GIT_AUTHOR_IDENT"); err != nil {
		where := ""
		if !h.local() {
			where = "実行先の中で、"
		}
		return fail("コミットに使う名前とメールが git に設定されていません。" + where + "git config --global user.name と user.email を設定してください")
	}

	// A step that settles a conflict starts from the merge of the branch the work goes into. What fits by
	// itself is done here; what does not is left in the files for the agent.
	var conflict *mergeConflict
	resolving, mergedAt := st.Action == store.ActionResolve, ""
	if resolving {
		base, baseAt, files, err := startMerge(ctx, h, t.root, wt, branch)
		if err != nil {
			return fail(err.Error())
		}
		if len(files) == 0 {
			say("マージ先の " + base + " を合流させました。衝突はありませんでした")
			_, err := e.Store.FinishStep(bg, st.ID, store.StepDone, "マージ先の "+base+" を作業用ブランチ "+branch+" に合流させました。衝突はなく、解消するものはありませんでした。", "")
			return err
		}
		conflict, mergedAt = &mergeConflict{base, files}, baseAt
		say("マージ先の " + base + " を合流させました。衝突しているファイル：" + strings.Join(files, "、"))
	}

	if ops, err = e.runOps(ctx, h, wt, ops, say); err != nil {
		return err
	}
	in, err := withOps(input, ops, st.Result, h.shell())
	if err != nil {
		return err
	}
	// What the step asked the human so far, how often it ran out of time, and what the task's other steps
	// left for it.
	qs, err := e.Store.ListStepQuestions(ctx, st.ID)
	if err != nil {
		return err
	}
	resumes, err := e.Store.StepResumes(ctx, st.ID)
	if err != nil {
		return err
	}
	notes, err := e.Store.TaskNotes(ctx, st)
	if err != nil {
		return err
	}
	scratch := h.join(wt, scratchDir)
	in["answers"], in["may_ask"], in["interrupted"] = answersIn(qs), len(qs) < maxStepQuestions, resumes > 0
	if len(qs) > 0 || resumes > 0 {
		in["progress_so_far"] = st.Result
	}
	if conflict != nil {
		// A merge is under way in the folder: it is finished or given up in this one go.
		in["merge_conflict"], in["may_ask"], in["may_request_commands"] = conflict, false, false
	}
	in["task_notes"], in["repository_guide"], in["can_use_web"] = notes, e.guide(ctx, t, wt), t.env.AllowWeb
	in["scratch_dir"], in["browser"] = scratch, nil
	in["artifacts"] = e.artifactsIn(ctx, t, st.TaskID)
	if pics, err := e.attachImages(ctx, h, scratch, st.TaskID); err != nil {
		return fail("添付された画像を作業フォルダに用意できませんでした（" + err.Error() + "）")
	} else if len(pics) > 0 {
		in["images"] = pics
	}
	if t.env.AllowShell {
		if b := findBrowser(ctx, h); b != "" {
			in["browser"] = browserIn(b, scratch, h)
		}
	}
	var out struct {
		Result        string         `json:"result"`
		Succeeded     bool           `json:"succeeded"`
		FailureReason string         `json:"failure_reason"`
		Commands      []askedCommand `json:"commands"`
		Question      string         `json:"question"`
		Options       []string       `json:"question_options"`
		Notes         string         `json:"notes"`
	}
	timedOut := false
	err = e.traced(ctx, "run", "", st.TaskID, t.agent, in, &out, limit, func(ctx context.Context, in string) (llm.Response, error) {
		resp, err := e.Coder.Code(ctx, llm.CodeRequest{Request: llm.Request{System: codePrompt, Input: in, Schema: codeSchema, Model: t.agent},
			Dir: wt, Distro: h.distro, AllowShell: t.env.AllowShell, AllowWeb: t.env.AllowWeb, Native: t.env.Native, Progress: say, Herdr: inHerdr,
			Env: h.gitEnv()})
		timedOut = err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)
		return resp, err
	})
	// The pictures the agent took are for the human; the rest of its scratch folder is of no use any more.
	shots := e.collectShots(bg, h, scratch, st.ID)
	h.removeAll(bg, scratch)
	stage := stageAll
	if resolving {
		// A merge that was not settled is given up as a whole: half of one must never be committed.
		why := ""
		asked, _ := stop.requested()
		switch {
		case err != nil && asked:
			why = "ユーザーが止めました"
		case err != nil && timedOut && ctx.Err() == nil:
			why = "制限時間（" + minutes + "分）のうちに終わりませんでした"
		case err != nil:
			return err
		case !out.Succeeded:
			if why = strings.TrimSpace(out.FailureReason); why == "" {
				why = "衝突を解消できませんでした"
			}
		default:
			if left := markersLeft(bg, h, wt, conflict.Files); len(left) > 0 {
				why = "衝突の印（<<<<<<< など）が残っています：" + strings.Join(left, "、")
			}
		}
		if why != "" {
			say("衝突を解消できなかったので、合流を取り消します")
			h.git(bg, wt, "merge", "--abort")
			_, err := e.Store.FinishStep(bg, st.ID, store.StepFailed, strings.TrimSpace(out.Result), why+"（合流は取り消しました。作業用ブランチは元のままです）")
			return err
		}
		out.Commands, out.Question = nil, ""
	}
	if asked, discard := stop.requested(); err != nil && asked {
		// The human stopped the step. The work so far is thrown away, or committed below like any other work.
		out.Commands, out.Question, out.Succeeded = nil, "", false
		out.Result = strings.TrimSpace(st.Result)
		if discard {
			say("ユーザーが止めました。ここまでの変更を捨てます")
			// Back to where the step began, not only this run of it: what it committed when it ran out of time
			// and was started again is its work too.
			began, left := stepBegan(bg, h, wt, before, st.ID)
			h.git(bg, wt, "reset", "--hard", began)
			h.git(bg, wt, "clean", "-fd", "--", ".", ":(exclude)"+scratchDir, ":(exclude).kanbo-step")
			why := "ユーザーが止めました（このステップの変更は捨てました）"
			if left {
				why = "ユーザーが止めました（今回の変更は捨てました。このステップが以前に途中まで記録したコミットは、作業用ブランチに残っています）"
			}
			_, err := e.Store.FinishStep(bg, st.ID, store.StepFailed, out.Result, why)
			return err
		}
		say("ユーザーが止めました。ここまでの変更を残します")
		out.FailureReason = "ユーザーが止めました（そこまでの変更は作業用ブランチに残しています）"
	} else if err != nil {
		if !timedOut || ctx.Err() != nil {
			return err
		}
		// Out of time. What was changed so far is kept on the branch, and the step is started again from
		// there; after a few times it ends as it is.
		say("制限時間（" + minutes + "分）になったので、エージェントを止めました")
		if resumes < maxStepResumes {
			changed := "ファイルの変更はまだありませんでした。"
			h.git(bg, wt, stage...)
			if stat, _ := h.git(bg, wt, "diff", "--cached", "--stat"); stat != "" {
				if _, err := h.gitSigned(bg, wt, st.ID, "commit", "--no-verify", "-m", st.Title+"（途中）\n\nKanbo step "+st.ID); err != nil {
					keep = true
					return fail("途中の変更をコミットできませんでした（" + err.Error() + "）。変更は " + kept() + " に残しています")
				}
				changed = "そこまでの変更はフォルダに残っています：\n" + stat
			}
			say("続きから再開します（" + strconv.Itoa(resumes+1) + "回目）")
			return e.Store.ResumeStep(bg, st.ID, strings.TrimSpace(st.Result+"\n\n（制限時間 "+minutes+" 分で中断されました。"+changed+"）"))
		}
		out.Result, out.Succeeded, out.Commands, out.Question = st.Result, false, nil, ""
		out.FailureReason = "制限時間（" + minutes + "分）のうちに終わりませんでした。続きからの再開も " + strconv.Itoa(maxStepResumes) + " 回行いました"
	}

	// Commit whatever was changed, also when the agent says it did not reach the goal: nothing is lost.
	// The commit runs no hooks. It is signed with Kanbo's own key where one is chosen (see host.gitSigned);
	// otherwise it follows the repository's settings, like a commit of the user's.
	note := "ファイルの変更はありませんでした。"
	say("エージェントの作業が終わりました。変更を記録します")
	if _, err := h.git(bg, wt, stage...); err != nil {
		keep = true
		return fail("変更を記録できませんでした（" + err.Error() + "）。変更は " + kept() + " に残しています")
	}
	// A merge is committed even when settling it changed nothing against the work branch.
	if staged, _ := h.git(bg, wt, "diff", "--cached", "--name-only"); staged != "" || resolving {
		title := st.Title
		if resolving {
			title = conflict.Into + " を合流し、衝突を解消"
		}
		if _, err := h.gitSigned(bg, wt, st.ID, "commit", "--no-verify", "-m", title+"\n\nKanbo step "+st.ID); err != nil {
			keep = true
			return fail("変更をコミットできませんでした（" + err.Error() + "）。変更は " + kept() + " に残しています")
		}
	}
	// A step that stopped for its commands has committed before: its changes count from its first commit.
	first := before
	if log, err := h.git(bg, wt, "log", "--format=%H", "--fixed-strings", "--grep=Kanbo step "+st.ID, before); err == nil && log != "" {
		if parent, err := h.git(bg, wt, "rev-parse", log[strings.LastIndexByte(log, '\n')+1:]+"^"); err == nil {
			first = parent
		}
	}
	if resolving {
		first = mergedAt // what the work branch now adds to the branch it goes into
	}
	if after, _ := h.git(bg, wt, "rev-parse", "HEAD"); after != first {
		stat, _ := h.git(bg, wt, "diff", "--stat", first, after)
		diff, _ := h.git(bg, wt, "diff", first, after)
		if err := e.Store.SaveStepRun(bg, st.ID, branch, truncate(diff, maxDiff)); err != nil {
			return err
		}
		note = "変更をブランチ " + branch + " にコミットしました（" + t.root + "）。\n" + stat
		if h.under(bg, t.root, t.env.PushRepos) {
			pctx, cancel := context.WithTimeout(bg, 2*time.Minute)
			if _, err := h.git(pctx, wt, "push", "-u", "origin", branch); err != nil {
				note += "\npush はできませんでした（" + err.Error() + "）。"
			} else {
				note += "\norigin に push しました。"
			}
			cancel()
		}
	}

	if n := truncate(strings.TrimSpace(out.Notes), maxNotes); n != "" {
		if err := e.Store.SetStepNotes(bg, st.ID, n); err != nil {
			return err
		}
	}
	if len(shots) > 0 {
		say("画面の画像を " + strconv.Itoa(len(shots)) + " 枚残しました")
		note += "\n画面の画像を " + strconv.Itoa(len(shots)) + " 枚残しました（このステップの表示で見られます）。"
	}

	// The agent needs the human to decide something: stop here, and go on with the answer.
	if q := truncate(strings.TrimSpace(out.Question), 500); q != "" && len(qs) < maxStepQuestions {
		say("ユーザーへの質問があります：" + q)
		e.notify("Kanbo：作業の途中で質問があります", st.Title+"："+q)
		return e.Store.AskStep(bg, st.ID, strings.TrimSpace(out.Result), q, cleanOptions(out.Options))
	}

	// The agent needs something done that it may not do itself: stop here, and go on once that is settled.
	if asked := wanted(out.Commands, len(ops)); len(asked) > 0 {
		say("Kanbo に実行を頼む操作があります（" + strconv.Itoa(len(asked)) + "件）")
		return e.Store.RequestOps(bg, st.ID, strings.TrimSpace(out.Result), asked, autoOps)
	}

	state, reason := store.StepDone, ""
	if !out.Succeeded {
		state, reason = store.StepFailed, strings.TrimSpace(out.FailureReason)
		if reason == "" {
			reason = "このステップは目的を達成できませんでした"
		}
	}
	_, err = e.Store.FinishStep(bg, st.ID, state, strings.TrimSpace(out.Result)+"\n\n"+note, reason)
	return err
}

// needsApproval reports whether a run must wait for the human. An environment can be set to run without
// asking, but only for requests the user wrote themselves: text from someone else could steer the changes.
func needsApproval(env store.Environment, st store.Step, sources []store.Event) bool {
	return !st.Approved && !(env.AutoRun && selfEntered(sources))
}

// stepBegan finds the commit the step started from: head, or below the commits the step itself made on top
// of each other when it ran out of time and was started again (they name the step). left says that older
// commits of the step are further down, under someone else's, where they cannot simply be dropped.
func stepBegan(ctx context.Context, h host, wt, head, stepID string) (began string, left bool) {
	mark := "Kanbo step " + stepID
	began = head
	for range maxStepResumes + 1 {
		msg, err := h.git(ctx, wt, "log", "-1", "--format=%B", began)
		if err != nil || !strings.Contains(msg, mark) {
			break
		}
		parent, err := h.git(ctx, wt, "rev-parse", "--verify", "--quiet", began+"^")
		if err != nil || parent == "" {
			break
		}
		began = parent
	}
	older, _ := h.git(ctx, wt, "log", "-1", "--format=%H", "--fixed-strings", "--grep="+mark, began)
	return began, older != ""
}

// stageAll stages a step's changes. Never commit the folders the agent and Kanbo pass things through.
var stageAll = []string{"add", "-A", "--", ".", ":(exclude)" + scratchDir, ":(exclude).kanbo-step"}

// reclaimKept takes back the folder an earlier step left behind when its commit failed (1Password locked,
// say). That folder still has the work branch checked out, with the step's changes in it: while it is there,
// no step can work on the branch again and it cannot be merged, so "やり直す" could only fail the same way.
// Doing the work again is the human saying the cause is gone: the changes are committed now, as they would
// have been then (signed as Kanbo's commits are now), and the folder goes. A folder that is not one of
// Kanbo's (beside wt) is left alone. It returns why it could not, in words; "" when nothing stands in the way.
func reclaimKept(ctx context.Context, h host, root, branch, wt string) string {
	parent := path.Dir(wt)
	if h.local() {
		parent = filepath.Dir(wt)
	}
	list, _ := h.git(ctx, root, "worktree", "list", "--porcelain")
	dir, kept := "", ""
	for _, line := range strings.Split(list, "\n") {
		line = strings.TrimSpace(line)
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			dir = h.clean(p)
		} else if line == "branch refs/heads/"+branch {
			kept = dir
			break
		}
	}
	if kept == "" || !h.under(ctx, kept, []string{parent}) {
		return ""
	}
	if _, err := h.git(ctx, kept, stageAll...); err != nil {
		return "前回コミットできなかった変更（" + kept + "）を記録できませんでした（" + err.Error() + "）。変更はそのフォルダに残しています"
	}
	if staged, _ := h.git(ctx, kept, "diff", "--cached", "--name-only"); staged != "" {
		if _, err := h.gitSigned(ctx, kept, "kept "+branch, "commit", "--no-verify", "-m", "前回コミットできなかった変更を記録"); err != nil {
			return "前回コミットできなかった変更（" + kept + "）を、もう一度コミットしようとしましたが失敗しました（" + err.Error() + "）。変更はそのフォルダに残しています"
		}
	}
	if _, err := h.git(ctx, root, "worktree", "remove", "--force", kept); err != nil {
		slog.Warn("remove kept worktree", "dir", kept, "err", err)
	}
	h.removeAll(ctx, kept)
	h.git(ctx, root, "worktree", "prune")
	return ""
}
