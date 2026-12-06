package engine

import (
	"context"
	"path"
	"path/filepath"
	"strings"
	"time"

	"kanbo/internal/store"
)

// The worktrees of a project's repository, for the screen that shows a repository with its working folders
// under it. They are listed with git in the repository's environment, the way Kanbo runs git for steps, and
// those Kanbo made for its own work (see run.go, home.go and land.go) are told apart from the user's.

// worktreesTimeout bounds the listing: a distribution that has to start, or a machine that does not answer,
// must not hold the screen up.
const worktreesTimeout = 15 * time.Second

// Worktrees lists the worktrees of a repository of a project. What keeps them from being listed is said in
// the answer's Note, with Available false; it is never an error.
func (e *Engine) Worktrees(ctx context.Context, repo store.Repo) store.Worktrees {
	out := store.Worktrees{RepoID: repo.ID, Path: repo.Path, Worktrees: []store.Worktree{}}
	env, ok, why := e.repoEnv(ctx, repo)
	if !ok {
		out.Note = why
		return out
	}
	out.Environment = env.Name
	ctx, cancel := context.WithTimeout(ctx, worktreesTimeout)
	defer cancel()
	h := hostOf(env)
	if !h.local() && !strings.HasPrefix(repo.Path, "/") {
		out.Note = "実行環境「" + env.Name + "」のリポジトリは / から始まるパスで書いてください"
		return out
	}
	if h.local() && !h.isDir(ctx, repo.Path) {
		out.Note = "フォルダが見つかりません（" + repo.Path + "）"
		return out
	}
	list, err := h.git(ctx, repo.Path, "worktree", "list", "--porcelain")
	if err != nil {
		switch {
		case ctx.Err() != nil:
			out.Note = "実行環境「" + env.Name + "」から時間内に答えがありませんでした"
		default:
			out.Note = "worktree を一覧できませんでした（" + err.Error() + "）"
		}
		return out
	}
	mine := e.kanboRoots(ctx, h)
	out.Worktrees = parseWorktrees(list, h, mine)
	out.Available = true
	return out
}

// repoEnv is the environment a repository's git runs in: its own, or else the default one, or else this
// machine as it is.
func (e *Engine) repoEnv(ctx context.Context, repo store.Repo) (env store.Environment, ok bool, why string) {
	if repo.EnvID != "" {
		env, err := e.Store.GetEnvironment(ctx, repo.EnvID)
		switch {
		case err != nil:
			return env, false, "リポジトリの実行環境が見つかりません"
		case !env.Enabled:
			return env, false, "実行環境「" + env.Name + "」は無効になっています"
		}
		return env, true, ""
	}
	envs, _, err := e.Store.Routing(ctx)
	if err != nil {
		return env, false, "実行環境を読めませんでした（" + err.Error() + "）"
	}
	for _, env := range envs {
		if env.Default && env.Enabled {
			return env, true, ""
		}
	}
	return store.Environment{Name: "このPC", Kind: store.EnvLocal, Enabled: true}, true, ""
}

// kanboRoots are the folders Kanbo makes its worktrees in on the host: under WorkRoot on this machine,
// under ~/.kanbo in a distribution or on a remote machine.
func (e *Engine) kanboRoots(ctx context.Context, h host) []string {
	if h.local() {
		if e.WorkRoot == "" {
			return nil
		}
		return []string{e.WorkRoot}
	}
	home, err := h.output(ctx, "sh", "-c", `printf %s "$HOME"`)
	if err != nil || !strings.HasPrefix(home, "/") {
		return nil
	}
	return []string{path.Join(home, ".kanbo")}
}

// parseWorktrees reads what git worktree list --porcelain printed: one block per worktree, the
// repository's own folder first. roots are where Kanbo makes worktrees of its own.
func parseWorktrees(list string, h host, roots []string) []store.Worktree {
	out := []store.Worktree{}
	var cur *store.Worktree
	for _, line := range strings.Split(strings.ReplaceAll(list, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		key, val, _ := strings.Cut(line, " ")
		if key == "worktree" {
			out = append(out, store.Worktree{Path: h.clean(val), Main: len(out) == 0})
			cur = &out[len(out)-1]
			continue
		}
		if cur == nil {
			continue
		}
		switch key {
		case "HEAD":
			cur.Head = val
		case "branch":
			cur.Branch = strings.TrimPrefix(val, "refs/heads/")
		case "detached":
			cur.Detached = true
		case "bare":
			cur.Bare = true
		case "locked":
			cur.Locked = true
		case "prunable":
			cur.Prunable = true
		}
	}
	for i := range out {
		kanboKind(&out[i], h, roots)
	}
	return out
}

// kanboKind marks a worktree Kanbo made: one in the folders it makes them in, or one on a task's work
// branch (kanbo/<task id>) wherever it is.
func kanboKind(w *store.Worktree, h host, roots []string) {
	if w.Main {
		return
	}
	if id, ok := strings.CutPrefix(w.Branch, "kanbo/"); ok && strings.HasPrefix(id, "task_") {
		w.TaskID = id
	}
	in := false
	for _, r := range roots {
		if h.local() && store.Under(realPath(w.Path), realPath(r)) || !h.local() && strings.HasPrefix(w.Path, strings.TrimRight(r, "/")+"/") {
			in = true
		}
	}
	if !in && w.TaskID == "" {
		return
	}
	w.Kanbo = true
	p := w.Path
	if h.local() {
		p = filepath.ToSlash(p)
	}
	base, parent := path.Base(p), path.Base(path.Dir(p))
	switch {
	case parent == "herdr":
		w.KanboKind = "herdr"
	case strings.HasPrefix(base, "home-"):
		w.KanboKind = "home"
	case strings.HasPrefix(base, "check_"):
		w.KanboKind = "check"
	default:
		w.KanboKind = "step"
		w.StepID = store.DevStepID(p)
	}
}
