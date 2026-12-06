package server

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"testing/fstest"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

type devWorktreesFake struct{ stepID, taskID string }

func (f devWorktreesFake) Worktrees(_ context.Context, r store.Repo) store.Worktrees {
	return store.Worktrees{RepoID: r.ID, Path: r.Path, Available: true, Worktrees: []store.Worktree{
		{Path: r.Path, Branch: "main", Main: true},
		{Path: `D:\kanbo\data\worktrees\` + f.stepID, Branch: "kanbo/" + f.taskID, Kanbo: true, KanboKind: "step", TaskID: f.taskID, StepID: f.stepID},
	}}
}

func TestProjectDev(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	p, _ := st.SaveProject(ctx, store.Project{Name: "K", Kind: store.KindDev, Repo: `D:\src\kanbo`})
	env, err := st.SaveEnvironment(ctx, store.Environment{Name: "PC", Kind: store.EnvLocal, MaxParallel: 1, Enabled: true, Agent: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	ev, _ := st.AddRepoEvent(ctx, store.ChannelManual, store.SenderSelf, "x", "", p.Repos[0].ID)
	task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, "直す", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.StartTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	root, err := st.BeginRound(ctx, task.ID, []string{ev.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreatePlan(ctx, root.ID, store.CategoryCoding, []store.PlanPart{
		{Key: "a", Title: "調べる", Category: store.CategoryCoding, Repo: `D:\src\kanbo`, Route: store.Route{EnvID: env.ID}},
		{Key: "b", Title: "まとめる", Category: "research"},
	}); err != nil {
		t.Fatal(err)
	}
	steps, _ := st.ListSteps(ctx, task.ID)
	var codeStep string
	for _, s := range steps {
		if s.Repo != "" {
			codeStep = s.ID
		}
	}
	h := (&Server{Store: st, Hub: NewHub(), Wake: func() {}, UI: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Port: "8787",
		Agents: &llm.Registry{}, DefaultWork: "claude", Worktrees: devWorktreesFake{stepID: codeStep, taskID: task.ID}}).Handler()

	var got struct {
		Dev      bool `json:"dev"`
		Sessions []struct {
			ID        string `json:"id"`
			RepoID    string `json:"repo_id"`
			Worktrees []struct {
				Path   string `json:"path"`
				RepoID string `json:"repo_id"`
			} `json:"worktrees"`
			Steps []struct {
				ID             string `json:"id"`
				Agent          string `json:"agent"`
				Provider       string `json:"provider"`
				CanChangeFiles bool   `json:"can_change_files"`
				Worktree       string `json:"worktree"`
			} `json:"steps"`
		} `json:"sessions"`
		Worktrees []store.Worktrees `json:"worktrees"`
	}
	w := do(h, "GET", "/api/projects/"+p.ID+"/dev", "", nil)
	if json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusOK || !got.Dev || len(got.Sessions) != 1 || got.Worktrees != nil {
		t.Fatalf("dev: %d %s", w.Code, w.Body.String())
	}
	se := got.Sessions[0]
	if se.ID != task.ID || se.RepoID != p.Repos[0].ID || len(se.Steps) != len(steps) {
		t.Fatalf("session: %s", w.Body.String())
	}
	for _, s := range se.Steps {
		switch {
		case s.ID == codeStep && (s.Agent != "codex" || s.Provider != "codex" || s.CanChangeFiles):
			t.Errorf("a step in an environment of Codex runs Codex and cannot change files: %+v", s)
		case s.ID != codeStep && s.Agent != "claude":
			t.Errorf("a step without an environment runs the default agent: %+v", s)
		case s.Worktree != "":
			t.Errorf("no worktree unless asked for: %+v", s)
		}
	}

	w = do(h, "GET", "/api/projects/"+p.ID+"/dev?worktrees=1", "", nil)
	if json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusOK || len(got.Worktrees) != 1 {
		t.Fatalf("with worktrees: %d %s", w.Code, w.Body.String())
	}
	se = got.Sessions[0]
	if len(se.Worktrees) != 1 || se.Worktrees[0].RepoID != p.Repos[0].ID {
		t.Errorf("worktrees of the session: %s", w.Body.String())
	}
	for _, s := range se.Steps {
		if (s.ID == codeStep) != (s.Worktree != "") {
			t.Errorf("worktree of a step: %+v", s)
		}
	}
	if w := do(h, "GET", "/api/projects/proj_none/dev", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown project: %d", w.Code)
	}
}
