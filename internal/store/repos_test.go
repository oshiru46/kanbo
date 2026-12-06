package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func openRepoTest(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

// A project from before projects had several repositories becomes a project of one, once: a repository the
// user removes afterwards is not brought back.
func TestOldProjectsGetTheirRepository(t *testing.T) {
	ctx := context.Background()
	s, path := openRepoTest(t)
	env, err := s.SaveEnvironment(ctx, Environment{Name: "PC", Kind: EnvLocal, MaxParallel: 1, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	// As an older Kanbo left it: the repository on the project, nothing in project_repos, not yet moved.
	if _, err := s.db.Exec(`INSERT INTO projects(id,name,repo,env_id,created_at) VALUES('proj_old','Old',?,?,1),('proj_none','None','','',2)`, `D:\work\old-repo\`, env.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DELETE FROM settings WHERE key='moved_project_repos'`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p, err := s.GetProject(ctx, "proj_old")
	if err != nil || len(p.Repos) != 1 {
		t.Fatalf("project: %+v %v", p, err)
	}
	if r := p.Repos[0]; r.Name != "old-repo" || r.Path != `D:\work\old-repo\` || r.EnvID != env.ID || p.Repo != r.Path || p.EnvID != env.ID {
		t.Errorf("repository: %+v (project %q %q)", r, p.Repo, p.EnvID)
	}
	if none, _ := s.GetProject(ctx, "proj_none"); len(none.Repos) != 0 {
		t.Errorf("a project without a repository must stay without: %+v", none.Repos)
	}
	if err := s.DeleteRepo(ctx, p.Repos[0].ID); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if p, _ := s.GetProject(ctx, "proj_old"); len(p.Repos) != 0 || p.Repo != "" || p.EnvID != "" {
		t.Errorf("the removed repository came back: %+v %q", p.Repos, p.Repo)
	}
}

func TestRepos(t *testing.T) {
	ctx := context.Background()
	s, _ := openRepoTest(t)
	p, err := s.SaveProject(ctx, Project{Name: "Big"})
	if err != nil || len(p.Repos) != 0 {
		t.Fatalf("project: %+v %v", p, err)
	}
	a, err := s.SaveRepo(ctx, Repo{ProjectID: p.ID, Path: " /home/me/api/ ", Description: "API"})
	if err != nil || a.Name != "api" || a.Path != "/home/me/api/" || a.Position != 1 {
		t.Fatalf("repo: %+v %v", a, err)
	}
	b, err := s.SaveRepo(ctx, Repo{ProjectID: p.ID, Name: "front", Path: `D:\src\web`})
	if err != nil || b.Position != 2 {
		t.Fatalf("repo: %+v %v", b, err)
	}
	for name, bad := range map[string]Repo{
		"no path":         {ProjectID: p.ID, Name: "x"},
		"same name":       {ProjectID: p.ID, Name: "API", Path: "/elsewhere"},
		"same path":       {ProjectID: p.ID, Name: "other", Path: `d:/src/web/`},
		"unknown env":     {ProjectID: p.ID, Path: "/x", EnvID: "env_none"},
		"unknown project": {ProjectID: "proj_none", Path: "/x"},
	} {
		if _, err := s.SaveRepo(ctx, bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The project's own repository is its first one, and follows the order.
	if got, _ := s.GetProject(ctx, p.ID); got.Repo != a.Path || len(got.Repos) != 2 {
		t.Errorf("project: %q %+v", got.Repo, got.Repos)
	}
	if err := s.MoveRepo(ctx, b.ID, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetProject(ctx, p.ID); got.Repo != b.Path || got.Repos[0].ID != b.ID {
		t.Errorf("after moving: %q %+v", got.Repo, got.Repos)
	}
	// Changing keeps the project and the place in the order.
	b.Description, b.ProjectID = "画面", "proj_other"
	if b2, err := s.SaveRepo(ctx, b); err != nil || b2.ProjectID != p.ID || b2.Position != 1 || b2.Description != "画面" {
		t.Errorf("update: %+v %v", b2, err)
	}

	// Things of a repository, and narrowing to it.
	if _, _, err := s.AddRepoCandidate(ctx, p.ID, a.ID, "API の候補", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddRepoCandidate(ctx, p.ID, "", "全体の候補", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddRepoCandidate(ctx, p.ID, "repo_none", "x", ""); !errors.Is(err, ErrBadInput) {
		t.Errorf("a repository of no project: %v", err)
	}
	if cs, _ := s.ListCandidates(ctx, p.ID, OnlyRepo(a.ID)); len(cs) != 1 || cs[0].Title != "API の候補" || cs[0].RepoID != a.ID {
		t.Errorf("of the repository: %+v", cs)
	}
	if cs, _ := s.ListCandidates(ctx, p.ID, OnlyRepo("")); len(cs) != 1 || cs[0].Title != "全体の候補" {
		t.Errorf("of the project: %+v", cs)
	}
	if cs, _ := s.ListCandidates(ctx, p.ID, AllRepos); len(cs) != 2 {
		t.Errorf("all: %+v", cs)
	}
	if _, err := s.AddRepoChatMessage(ctx, p.ID, a.ID, ChatHuman, "API の話"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddChatMessage(ctx, p.ID, ChatHuman, "全体の話"); err != nil {
		t.Fatal(err)
	}
	if ms, _ := s.ListRepoChat(ctx, p.ID, OnlyRepo(a.ID), 0); len(ms) != 1 || ms[0].Text != "API の話" || ms[0].RepoID != a.ID {
		t.Errorf("chat of the repository: %+v", ms)
	}
	if ms, _ := s.ListChat(ctx, p.ID, 0); len(ms) != 2 {
		t.Errorf("all the chat: %+v", ms)
	}

	// A request given in a repository makes a task of that repository, and an artifact of the task is too.
	ev, err := s.AddRepoEvent(ctx, ChannelManual, SenderSelf, "直して", "", a.ID)
	if err != nil {
		t.Fatal(err)
	}
	task, _, err := s.CreateTaskFromEvent(ctx, ev.ID, "直す", false, "")
	if err != nil || task.RepoID != a.ID {
		t.Fatalf("task: %+v %v", task, err)
	}
	if got, _ := s.GetTask(ctx, task.ID); got.RepoID != a.ID {
		t.Errorf("stored task: %+v", got)
	}
	art, _, err := s.SaveArtifact(ctx, p.ID, "案", task.ID, []byte("<p>x</p>"), nil)
	if err != nil || art.RepoID != a.ID {
		t.Fatalf("artifact: %+v %v", art, err)
	}
	if art, _, err := s.SaveRepoArtifact(ctx, "Big", "front", "画面案", "", []byte("<p>y</p>"), nil); err != nil || art.RepoID != b.ID {
		t.Errorf("artifact named for a repository: %+v %v", art, err)
	}
	if _, _, err := s.SaveRepoArtifact(ctx, p.ID, "nothing", "z", "", []byte("<p>z</p>"), nil); !errors.Is(err, ErrBadInput) {
		t.Errorf("an unknown repository: %v", err)
	}
	if as, _ := s.ListRepoArtifacts(ctx, p.ID, OnlyRepo(a.ID)); len(as) != 1 || as[0].Title != "案" {
		t.Errorf("artifacts of the repository: %+v", as)
	}

	// Removing a repository leaves what was of it to the project as a whole.
	if err := s.DeleteRepo(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if cs, _ := s.ListCandidates(ctx, p.ID, OnlyRepo("")); len(cs) != 2 {
		t.Errorf("candidates after removing: %+v", cs)
	}
	if got, _ := s.GetTask(ctx, task.ID); got.RepoID != "" {
		t.Errorf("task after removing: %+v", got)
	}
	if as, _ := s.ListRepoArtifacts(ctx, p.ID, OnlyRepo("")); len(as) != 1 {
		t.Errorf("artifacts after removing: %+v", as)
	}
	if err := s.DeleteRepo(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("removing twice: %v", err)
	}
}

// Saving a project with one repository, as the screen did before projects had several, changes its first
// repository.
func TestSaveProjectKeepsItsMainRepo(t *testing.T) {
	ctx := context.Background()
	s, _ := openRepoTest(t)
	p, err := s.SaveProject(ctx, Project{Name: "K", Repo: `D:\a\kanbo`})
	if err != nil || len(p.Repos) != 1 || p.Repos[0].Name != "kanbo" {
		t.Fatalf("create: %+v %v", p, err)
	}
	p.Repo = `D:\b\kanbo2`
	if p, err = s.SaveProject(ctx, p); err != nil || len(p.Repos) != 1 || p.Repos[0].Path != `D:\b\kanbo2` || p.Repos[0].Name != "kanbo2" {
		t.Fatalf("update: %+v %v", p, err)
	}
	if _, err := s.SaveRepo(ctx, Repo{ProjectID: p.ID, Path: "/second"}); err != nil {
		t.Fatal(err)
	}
	// With several, saving without a repository (an older screen) keeps them.
	p.Repo = ""
	if p, err = s.SaveProject(ctx, p); err != nil || len(p.Repos) != 2 || p.Repo != `D:\b\kanbo2` {
		t.Fatalf("several: %+v %v", p, err)
	}
	if err := s.DeleteProject(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM project_repos`).Scan(&n)
	if n != 0 {
		t.Errorf("repositories left after the project: %d", n)
	}
}

func TestProjectBranches(t *testing.T) {
	ctx := context.Background()
	s, _ := openRepoTest(t)
	p, _ := s.SaveProject(ctx, Project{Name: "P"})
	a, _ := s.SaveRepo(ctx, Repo{ProjectID: p.ID, Path: `D:\src\api`})
	b, _ := s.SaveRepo(ctx, Repo{ProjectID: p.ID, Path: `D:\src\web`})
	other, _ := s.SaveProject(ctx, Project{Name: "Other"})
	mk := func(repoID, folder string) string {
		ev, err := s.AddRepoEvent(ctx, ChannelManual, SenderSelf, "x", "", repoID)
		if err != nil {
			t.Fatal(err)
		}
		task, _, err := s.CreateTaskFromEvent(ctx, ev.ID, "t", false, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO steps(id,task_id,rev,seq,kind,title,state,created_at,branch,repo) VALUES(?,?,1,1,'code','s',?,1,?,?)`,
			newID("step"), task.ID, StepDone, "kanbo/"+task.ID, folder); err != nil {
			t.Fatal(err)
		}
		return task.ID
	}
	ofA := mk(a.ID, `D:\src\api`)           // the task says its repository
	inB := mk("", `d:/src/web/sub`)         // found by the folder the work was done in
	elsewhere := mk("", `D:\src\unrelated`) // of no project
	all, err := s.ProjectBranches(ctx, p.ID, AllRepos)
	if err != nil || len(all) != 2 {
		t.Fatalf("all: %+v %v", all, err)
	}
	for _, br := range all {
		if br.TaskID == elsewhere || (br.TaskID == ofA && br.RepoID != a.ID) || (br.TaskID == inB && br.RepoID != b.ID) {
			t.Errorf("branch: %+v", br)
		}
	}
	if only, _ := s.ProjectBranches(ctx, p.ID, OnlyRepo(b.ID)); len(only) != 1 || only[0].TaskID != inB {
		t.Errorf("of the repository: %+v", only)
	}
	if none, _ := s.ProjectBranches(ctx, other.ID, AllRepos); len(none) != 0 {
		t.Errorf("another project: %+v", none)
	}
	if _, err := s.ProjectBranches(ctx, "proj_none", AllRepos); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown project: %v", err)
	}
}
