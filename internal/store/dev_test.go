package store

import (
	"context"
	"errors"
	"testing"
)

func TestDevView(t *testing.T) {
	ctx := context.Background()
	s, _ := openRepoTest(t)
	p, _ := s.SaveProject(ctx, Project{Name: "P", Kind: KindDev})
	if v, err := s.DevView(ctx, p.ID, DevQuery{}); err != nil || v.Dev || len(v.Sessions) != 0 || len(v.Repos) != 0 {
		t.Fatalf("a development project without a repository: %+v %v", v, err)
	}
	api, _ := s.SaveRepo(ctx, Repo{ProjectID: p.ID, Path: `D:\src\api`})
	web, _ := s.SaveRepo(ctx, Repo{ProjectID: p.ID, Path: `D:\src\web`})
	docs, _ := s.SaveRepo(ctx, Repo{ProjectID: p.ID, Path: `D:\src\docs`})
	mk := func(repoID, state string) string {
		ev, err := s.AddRepoEvent(ctx, ChannelManual, SenderSelf, "x", "", repoID)
		if err != nil {
			t.Fatal(err)
		}
		task, _, err := s.CreateTaskFromEvent(ctx, ev.ID, "t", false, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE tasks SET state=?, updated_at=? WHERE id=?`, state, 1000, task.ID); err != nil {
			t.Fatal(err)
		}
		return task.ID
	}
	step := func(taskID string, seq int, state, folder, branch, landed string, start, end int64) string {
		id := newID("step")
		if _, err := s.db.Exec(`INSERT INTO steps(id,task_id,rev,seq,kind,title,state,created_at,started_at,finished_at,branch,landed,repo,env_id,agent)
			VALUES(?,?,1,?,'part','s',?,1,?,?,?,?,?,'','')`, id, taskID, seq, state, start, end, branch, landed, folder); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// One session over three repositories, taken in: it belongs to its task's repository (web) and is listed
	// under the others it worked in.
	multi := mk(web.ID, TaskDone)
	step(multi, 1, StepDone, `D:\src\api`, "kanbo/"+multi, LandMerged, 2000, 3000)
	step(multi, 2, StepDone, `d:/src/web/sub`, "kanbo/"+multi, LandMerged, 3000, 4000)
	step(multi, 3, StepDone, `D:\src\docs`, "kanbo/"+multi, LandMerged, 4000, 5000)
	// A session without a repository of its own: found by its step's folder, waiting to be taken in.
	merge := mk("", TaskDone)
	step(merge, 1, StepDone, `D:\src\api`, "kanbo/"+merge, "", 6000, 7000)
	// A running one, and one waiting for an answer.
	running := mk(api.ID, TaskRunning)
	step(running, 1, StepRunning, `D:\src\api`, "", "", 8000, 0)
	asked := mk(docs.ID, TaskWaitingHuman)
	step(asked, 1, StepDone, `D:\src\docs`, "", "", 500, 600)
	// Of no project.
	elsewhere := mk("", TaskDone)
	step(elsewhere, 1, StepDone, `D:\other`, "", "", 1, 2)

	v, err := s.DevView(ctx, p.ID, DevQuery{})
	if err != nil || !v.Dev || len(v.Repos) != 3 || len(v.Sessions) != 4 {
		t.Fatalf("view: %+v %v", v, err)
	}
	by := map[string]DevSession{}
	for _, se := range v.Sessions {
		by[se.ID] = se
	}
	if _, ok := by[elsewhere]; ok {
		t.Errorf("a session of no project is listed")
	}
	if v.Sessions[0].ID != running {
		t.Errorf("the most recently active first: %s", v.Sessions[0].ID)
	}
	m := by[multi]
	if m.RepoID != web.ID || len(m.RepoIDs) != 3 || m.RepoIDs[0] != web.ID || m.RepoIDs[1] != api.ID || m.RepoIDs[2] != docs.ID ||
		m.Status != DevDone || m.Needs || m.StartedAt != 2000 || m.FinishedAt != 5000 || m.Branch != "kanbo/"+multi || m.OpenBranch {
		t.Errorf("session over three repositories: %+v", m)
	}
	if m.Steps[0].RepoID != api.ID || m.Steps[1].RepoID != web.ID || m.Steps[2].RepoID != docs.ID {
		t.Errorf("repositories of the steps: %+v", m.Steps)
	}
	if g := by[merge]; g.RepoID != api.ID || g.Status != DevMerge || !g.Needs || !g.OpenBranch || g.WaitingSince != 7000 {
		t.Errorf("session waiting to be taken in: %+v", g)
	}
	if r := by[running]; r.Status != DevRunning || r.Needs || r.FinishedAt != 0 || r.LastActiveAt != 8000 {
		t.Errorf("running session: %+v", r)
	}
	if a := by[asked]; a.Status != DevQuestion || !a.Needs || a.WaitingSince != 600 {
		t.Errorf("session with a question: %+v", a)
	}
	counts := map[string]DevRepoCount{}
	for _, c := range v.Counts {
		counts[c.RepoID] = c
	}
	if c := counts[api.ID]; c.Sessions != 3 || c.Running != 1 || c.Needs != 1 || c.Branches != 1 {
		t.Errorf("counts of api: %+v", c)
	}
	if c := counts[docs.ID]; c.Sessions != 2 || c.Needs != 1 || c.Running != 0 {
		t.Errorf("counts of docs: %+v", c)
	}
	if v.Counts[0].RepoID != api.ID || len(v.Counts) != 3 {
		t.Errorf("counts in the project's order: %+v", v.Counts)
	}

	// Since leaves out what is old, but not what runs or waits for the human; Limit keeps the newest.
	if v, _ := s.DevView(ctx, p.ID, DevQuery{Since: 7500}); len(v.Sessions) != 3 || !v.More {
		t.Errorf("since: %+v", v.Sessions)
	}
	if v, _ := s.DevView(ctx, p.ID, DevQuery{Limit: 1}); len(v.Sessions) != 3 || !v.More {
		t.Errorf("limit: %+v", v.Sessions)
	}
	if _, err := s.DevView(ctx, "proj_none", DevQuery{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown project: %v", err)
	}
	other, _ := s.SaveProject(ctx, Project{Name: "O", Kind: KindOther, Repo: `D:\o`})
	if v, _ := s.DevView(ctx, other.ID, DevQuery{}); v.Dev {
		t.Errorf("a project of another kind is not a development project")
	}
}

func TestDevStepID(t *testing.T) {
	for in, want := range map[string]string{
		`D:\kanbo\data\worktrees\step_abc`: "step_abc",
		"/home/me/.kanbo/step_abc/":        "step_abc",
		`D:\kanbo\data\worktrees\home-12`:  "",
		"":                                 "",
	} {
		if got := DevStepID(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
