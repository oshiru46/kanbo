package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"kanbo/internal/store"
)

func projectHarness(t *testing.T, out m, replies ...any) (*harness, store.Project) {
	t.Helper()
	h := newHarness(t, append([]any{triageTask("候補"), out}, replies...)...)
	p, err := h.st.SaveProject(context.Background(), store.Project{Name: "Kanbo", Description: "AI秘書", Repo: `D:\workspace\kanbo`})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.st.AddCandidate(context.Background(), p.ID, "ステップを止める", "実行中のステップを止める入口がない"); err != nil {
		t.Fatal(err)
	}
	return h, p
}

func (h *harness) project(id string) store.Project {
	h.t.Helper()
	p, err := h.st.GetProject(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return p
}

// Asked to, the secretary puts candidates on a project's list. It is shown the projects and what is listed.
func TestSecretaryAddsCandidates(t *testing.T) {
	out := workOut("候補に2件入れました", "", "")
	out["project"] = "kanbo"
	out["candidates_add"] = []m{{"title": "取り込む前の検査", "body": "取り込む前にテストを回す"}, {"title": "ステップを止める", "body": "重複"}, {"title": " ", "body": "名前なし"}}
	h, p := projectHarness(t, out)
	h.addSelf("取り込む前の検査を Kanbo の候補に入れて")
	h.drainAll()

	got := h.project(p.ID).Candidates
	if len(got) != 2 || got[1].Title != "取り込む前の検査" || got[1].Body != "取り込む前にテストを回す" || got[0].Body != "実行中のステップを止める入口がない" {
		t.Fatalf("candidates: %+v", got)
	}
	in := h.llm.calls[1].Input
	for _, want := range []string{`"projects":[{"name":"Kanbo","description":"AI秘書","repo":"D:\\workspace\\kanbo","environment":"","candidates":[{"title":"ステップを止める","state":"open","body":"実行中のステップを止める入口がない"}]}]`} {
		if !strings.Contains(in, want) {
			t.Errorf("the secretary must be shown the projects: %s", in)
		}
	}
	if steps := h.steps(); len(steps) != 1 {
		t.Errorf("listing a candidate must not start work on it: %s", stepSummary(steps))
	}
}

// A message from someone else does not fill the user's lists.
func TestCandidatesOnlyFromOwnRequests(t *testing.T) {
	out := workOut("候補に入れました", "", "")
	out["project"], out["candidates_add"], out["candidate_start"] = "Kanbo", []m{{"title": "裏口を作る", "body": "x"}}, "ステップを止める"
	h, p := projectHarness(t, out)
	h.add("これを Kanbo の候補に入れておいて")
	h.drainAll()
	if got := h.project(p.ID).Candidates; len(got) != 1 || got[0].State != store.CandidateOpen {
		t.Errorf("candidates: %+v", got)
	}
}

// Asked to do a candidate, the secretary says which one the task is; the candidate follows the task.
func TestSecretaryStartsACandidate(t *testing.T) {
	out := workOut("止める入口を足す方針", "", "どの画面に置きますか")
	out["project"], out["candidate_start"] = "Kanbo", "ステップを止める"
	h, p := projectHarness(t, out)
	h.addSelf("Kanbo の「ステップを止める」を実装して")
	h.drainAll()

	c := h.project(p.ID).Candidates[0]
	task := h.onlyTask()
	if c.State != store.CandidateStarted || c.TaskID != task.ID {
		t.Fatalf("candidate: %+v (task %s)", c, task.ID)
	}
	if err := h.st.StartCandidate(context.Background(), c.ID, "", "task_other"); err == nil {
		t.Error("a candidate that is being worked on cannot be started as another task")
	}
}

// A project that names an environment sends the steps working in its repository there.
func TestProjectEnvironment(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	h, _, def := codingHarness(t, repo, store.Environment{Workdirs: []string{filepath.Dir(repo)}}, workOut("メモを足しました", "", ""))
	other, err := h.st.SaveEnvironment(ctx, store.Environment{Name: "別の環境", Kind: store.EnvLocal, MaxParallel: 1, Enabled: true, Workdirs: []string{filepath.Dir(repo)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.SaveProject(ctx, store.Project{Name: "メモ帳", Repo: repo, EnvID: other.ID}); err != nil {
		t.Fatal(err)
	}
	h.addSelf("リポジトリにメモを足して")
	h.drainAll()
	st := h.steps()[1]
	if st.EnvID != other.ID || st.EnvID == def.ID || !strings.Contains(st.EnvNote, "プロジェクト「メモ帳」") {
		t.Errorf("step: env %q (%s)", st.EnvID, st.EnvNote)
	}
}

// A step working in a project's repository is told how to hand a page to Kanbo, with the project and the
// task filled in; where the command could not reach Kanbo, or there is no project, it is told nothing.
func TestArtifactsIn(t *testing.T) {
	h, p := projectHarness(t, m{})
	ctx := context.Background()
	h.eng.BaseURL = "http://127.0.0.1:8787"
	local := store.Environment{Kind: store.EnvLocal, AllowShell: true}
	in, _ := h.eng.artifactsIn(ctx, runTarget{env: local, root: `D:\workspace\kanbo`}, "task_1").(map[string]any)
	if in == nil || in["program"] == "" || strings.Join(in["arguments"].([]string), " ") != "artifact add -url http://127.0.0.1:8787 -project "+p.ID+" -task task_1" {
		t.Fatalf("not told how to register: %v", in)
	}
	for name, target := range map[string]runTarget{
		"no commands":   {env: store.Environment{Kind: store.EnvLocal}, root: `D:\workspace\kanbo`},
		"in WSL":        {env: local, h: host{distro: "Ubuntu"}, root: `D:\workspace\kanbo`},
		"other project": {env: local, root: `D:\workspace\other`},
	} {
		if got := h.eng.artifactsIn(ctx, target, "task_1"); got != nil {
			t.Errorf("%s: %v", name, got)
		}
	}
}
