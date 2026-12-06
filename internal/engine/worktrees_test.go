package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"kanbo/internal/store"
)

// The worktrees of a repository are listed with the repository's own folder first, and those Kanbo made
// for its work are told apart from the user's.
func TestWorktrees(t *testing.T) {
	repo := newRepo(t)
	h := newHarness(t)
	h.eng.WorkRoot = filepath.Join(t.TempDir(), "worktrees")
	ctx := context.Background()
	mine := filepath.Join(t.TempDir(), "feature")
	mustGit(t, repo, "worktree", "add", "-q", "-b", "feature", mine)
	step := filepath.Join(h.eng.WorkRoot, "step_abc")
	mustGit(t, repo, "worktree", "add", "-q", "-b", "kanbo/task_123", step)
	check := filepath.Join(h.eng.WorkRoot, "check_x")
	mustGit(t, repo, "worktree", "add", "-q", "--detach", check)

	got := h.eng.Worktrees(ctx, store.Repo{ID: "repo_1", Path: repo})
	if !got.Available || got.Note != "" || got.Environment != "このPC" || len(got.Worktrees) != 4 {
		t.Fatalf("worktrees: %+v", got)
	}
	// git lists the repository's own folder first, then the others by path.
	main := got.Worktrees[0]
	var user, work, chk store.Worktree
	for _, w := range got.Worktrees[1:] {
		switch {
		case h.eng.sameFolder(w.Path, mine):
			user = w
		case h.eng.sameFolder(w.Path, step):
			work = w
		case h.eng.sameFolder(w.Path, check):
			chk = w
		}
	}
	if !main.Main || main.Kanbo || !h.eng.sameFolder(main.Path, repo) || main.Branch == "" || main.Head == "" {
		t.Errorf("main: %+v", main)
	}
	if user.Main || user.Kanbo || user.Branch != "feature" || !h.eng.sameFolder(user.Path, mine) {
		t.Errorf("the user's: %+v", user)
	}
	if !work.Kanbo || work.KanboKind != "step" || work.TaskID != "task_123" || work.StepID != "step_abc" || work.Branch != "kanbo/task_123" {
		t.Errorf("a step's: %+v", work)
	}
	if !chk.Kanbo || chk.KanboKind != "check" || !chk.Detached || chk.Branch != "" {
		t.Errorf("a check's: %+v", chk)
	}

	// Out of reach is not an error: the answer says why, with nothing listed.
	for name, r := range map[string]store.Repo{
		"no folder":    {Path: filepath.Join(t.TempDir(), "gone")},
		"not a repo":   {Path: t.TempDir()},
		"unknown env":  {Path: repo, EnvID: "env_none"},
		"relative WSL": {Path: `C:\x`, EnvID: wslEnv(t, h)},
	} {
		got := h.eng.Worktrees(ctx, r)
		if got.Available || got.Note == "" || got.Worktrees == nil || len(got.Worktrees) != 0 {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func wslEnv(t *testing.T, h *harness) string {
	t.Helper()
	env, err := h.st.SaveEnvironment(context.Background(), store.Environment{Name: "WSL", Kind: store.EnvWSL, Target: "Ubuntu", MaxParallel: 1, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return env.ID
}

func (e *Engine) sameFolder(a, b string) bool {
	ra, _ := filepath.EvalSymlinks(a)
	rb, _ := filepath.EvalSymlinks(b)
	return strings.EqualFold(filepath.Clean(ra), filepath.Clean(rb))
}

// What git prints for worktrees in a distribution: Linux paths, Kanbo's under ~/.kanbo.
func TestParseWorktreesRemote(t *testing.T) {
	list := "worktree /home/me/app\nHEAD 1111\nbranch refs/heads/main\n\n" +
		"worktree /home/me/.kanbo/worktrees/home-abcdef\nHEAD 2222\nbranch refs/heads/develop\n\n" +
		"worktree /home/me/.kanbo/herdr/app-1234\nHEAD 3333\nbranch refs/heads/kanbo/task_9\nlocked\n\n" +
		"worktree /home/me/app-hotfix\nHEAD 4444\nbranch refs/heads/hotfix\nprunable gitdir file points to non-existent location\n"
	got := parseWorktrees(list, host{distro: "Ubuntu"}, []string{"/home/me/.kanbo"})
	if len(got) != 4 {
		t.Fatalf("got %+v", got)
	}
	if !got[0].Main || got[0].Kanbo || got[0].Branch != "main" {
		t.Errorf("main: %+v", got[0])
	}
	if !got[1].Kanbo || got[1].KanboKind != "home" || got[1].Branch != "develop" {
		t.Errorf("home: %+v", got[1])
	}
	if !got[2].Kanbo || got[2].KanboKind != "herdr" || got[2].TaskID != "task_9" || !got[2].Locked {
		t.Errorf("herdr: %+v", got[2])
	}
	if got[3].Kanbo || !got[3].Prunable || got[3].Path != "/home/me/app-hotfix" {
		t.Errorf("the user's: %+v", got[3])
	}
}

// A coding step in one of a project's repositories runs in that repository's environment.
func TestRouteByRepository(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	mk := func(name string) store.Environment {
		env, err := h.st.SaveEnvironment(ctx, store.Environment{Name: name, Kind: store.EnvLocal, MaxParallel: 1, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	a, b := mk("A"), mk("B")
	p, _ := h.st.SaveProject(ctx, store.Project{Name: "Big", Repo: `D:\src\api`, EnvID: a.ID})
	if _, err := h.st.SaveRepo(ctx, store.Repo{ProjectID: p.ID, Name: "web", Path: `D:\src\web`, EnvID: b.ID}); err != nil {
		t.Fatal(err)
	}
	envs, rules, _ := h.st.Routing(ctx)
	if r := h.eng.pickRoute(ctx, envs, rules, "", `D:\src\api\cmd`); r.EnvID != a.ID {
		t.Errorf("api: %+v", r)
	}
	if r := h.eng.pickRoute(ctx, envs, rules, "", `D:\src\web`); r.EnvID != b.ID || !strings.Contains(r.Note, "リポジトリ「web」") {
		t.Errorf("web: %+v", r)
	}
}
