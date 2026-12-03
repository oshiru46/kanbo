package engine

import (
	"context"
	_ "embed"
	"errors"
	"log/slog"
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
	case env.Kind == store.EnvRemote:
		return t, "実行環境「" + env.Name + "」（リモート）での実行にはまだ対応していません"
	}
	h := hostOf(env)
	if !h.local() && !strings.HasPrefix(repo, "/") {
		return t, "実行環境「" + env.Name + "」は WSL なので、リポジトリの場所は WSL の中のパス（/ で始まる）で指定します"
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
			return t, "リポジトリの場所が WSL（" + env.Target + "）の中に見つかりません"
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
	return runTarget{env: env, h: h, root: h.clean(root), agent: agent}, ""
}

// run lets the agent work on the step in a worktree and records the outcome on the step.
// Problems with the repository fail the step with a readable reason; only a failed agent call is returned
// as an error, so that the job is retried.
// autoOps lets the commands the agent asks for through without waiting for the human.
func (e *Engine) run(ctx context.Context, st store.Step, t runTarget, input any, autoOps bool) error {
	// The cleanup must happen even when Kanbo is shutting down.
	bg := context.WithoutCancel(ctx)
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
	h, limit := t.h, e.CodeTimeout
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
	add := []string{"worktree", "add", "-b", branch, wt, "HEAD"}
	if existed {
		add = []string{"worktree", "add", wt, branch}
	}
	say("作業用フォルダを用意します（ブランチ " + branch + "）")
	if _, err := h.git(ctx, t.root, add...); err != nil {
		return fail("作業用のフォルダを用意できませんでした（" + err.Error() + "）")
	}
	if !existed {
		// Remember where the work started: that is where it is taken in when it is done.
		if base, err := h.git(ctx, t.root, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil && base != "" {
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
			where = "WSL の中で、"
		}
		return fail("コミットに使う名前とメールが git に設定されていません。" + where + "git config --global user.name と user.email を設定してください")
	}

	if ops, err = e.runOps(ctx, h, wt, ops, say); err != nil {
		return err
	}
	in, err := withOps(input, ops, st.Result, h.shell())
	if err != nil {
		return err
	}
	var out struct {
		Result        string         `json:"result"`
		Succeeded     bool           `json:"succeeded"`
		FailureReason string         `json:"failure_reason"`
		Commands      []askedCommand `json:"commands"`
	}
	err = e.traced(ctx, "run", "", st.TaskID, t.agent, in, &out, limit, func(ctx context.Context, in string) (llm.Response, error) {
		return e.Coder.Code(ctx, llm.CodeRequest{Request: llm.Request{System: codePrompt, Input: in, Schema: codeSchema, Model: t.agent},
			Dir: wt, Distro: h.distro, AllowShell: t.env.AllowShell, Progress: say, Herdr: inHerdr})
	})
	if err != nil {
		return err
	}

	// Commit whatever was changed, also when the agent says it did not reach the goal: nothing is lost.
	// The commit is not signed and runs no hooks; both belong to the user taking the branch in.
	note := "ファイルの変更はありませんでした。"
	say("エージェントの作業が終わりました。変更を記録します")
	if _, err := h.git(bg, wt, "add", "-A"); err != nil {
		keep = true
		return fail("変更を記録できませんでした（" + err.Error() + "）。変更は " + kept() + " に残しています")
	}
	if dirty, _ := h.git(bg, wt, "status", "--porcelain"); dirty != "" {
		if _, err := h.git(bg, wt, "-c", "commit.gpgsign=false", "commit", "--no-verify", "-m", st.Title+"\n\nKanbo step "+st.ID); err != nil {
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
