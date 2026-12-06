package server

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

type fakeWorktrees struct{}

func (fakeWorktrees) Worktrees(_ context.Context, r store.Repo) store.Worktrees {
	if strings.HasPrefix(r.Path, "/") {
		return store.Worktrees{RepoID: r.ID, Path: r.Path, Worktrees: []store.Worktree{}, Note: "届きません"}
	}
	return store.Worktrees{RepoID: r.ID, Path: r.Path, Available: true, Worktrees: []store.Worktree{
		{Path: r.Path, Branch: "main", Main: true},
		{Path: r.Path + "-feature", Branch: "feature"},
	}}
}

func TestRepoEndpoints(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := (&Server{Store: st, Hub: NewHub(), Wake: func() {}, UI: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Port: "8787",
		Agents: &llm.Registry{}, Worktrees: fakeWorktrees{}}).Handler()
	ctx := context.Background()
	p, _ := st.SaveProject(ctx, store.Project{Name: "Big"})
	base := "/api/projects/" + p.ID

	var made struct {
		Repo store.Repo `json:"repo"`
	}
	w := do(h, "POST", base+"/repos", `{"path":"D:\\src\\api","description":"API サーバー"}`, jsonCT)
	if json.Unmarshal(w.Body.Bytes(), &made); w.Code != http.StatusOK || made.Repo.Name != "api" || made.Repo.ProjectID != p.ID {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	api := made.Repo
	if w := do(h, "POST", base+"/repos", `{"name":"remote","path":"/home/me/web"}`, jsonCT); w.Code != http.StatusOK {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "POST", base+"/repos", `{"path":""}`, jsonCT); w.Code != http.StatusBadRequest {
		t.Errorf("no path: %d", w.Code)
	}
	if w := do(h, "POST", "/api/projects/proj_none/repos", `{"path":"/x"}`, jsonCT); w.Code != http.StatusNotFound {
		t.Errorf("unknown project: %d", w.Code)
	}
	if w := do(h, "PUT", "/api/repos/"+api.ID, `{"name":"api","path":"D:\\src\\api","description":"変えた"}`, jsonCT); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "変えた") {
		t.Errorf("update: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "GET", base+"/repos", "", nil); w.Code != http.StatusOK || strings.Count(w.Body.String(), `"path"`) != 2 {
		t.Errorf("list: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/api/projects", "", nil); !strings.Contains(w.Body.String(), `"repos":[{`) {
		t.Errorf("projects lack their repositories: %s", w.Body.String())
	}

	// The worktrees of one repository, and of all of them; one out of reach is answered, not failed.
	if w := do(h, "GET", "/api/repos/"+api.ID+"/worktrees", "", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"branch":"feature"`) || !strings.Contains(w.Body.String(), `"available":true`) {
		t.Errorf("worktrees: %d %s", w.Code, w.Body.String())
	}
	w = do(h, "GET", base+"/worktrees", "", nil)
	var all struct {
		Repos []store.Worktrees `json:"repos"`
	}
	if json.Unmarshal(w.Body.Bytes(), &all); w.Code != http.StatusOK || len(all.Repos) != 2 || !all.Repos[0].Available || all.Repos[1].Available || all.Repos[1].Note == "" {
		t.Errorf("project worktrees: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/api/repos/repo_none/worktrees", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown repository: %d", w.Code)
	}

	// Candidates and instructions of a repository, and narrowing to it.
	if w := do(h, "POST", base+"/candidates", `{"title":"API の候補","body":"","repo_id":"`+api.ID+`"}`, jsonCT); w.Code != http.StatusOK {
		t.Fatalf("candidate: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "POST", base+"/candidates", `{"title":"x","body":"","repo_id":"repo_none"}`, jsonCT); w.Code != http.StatusBadRequest {
		t.Errorf("candidate of no repository: %d", w.Code)
	}
	if w := do(h, "POST", base+"/candidates", `{"title":"全体","body":""}`, jsonCT); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	if w := do(h, "GET", base+"/candidates?repo="+api.ID, "", nil); strings.Count(w.Body.String(), `"title"`) != 1 || !strings.Contains(w.Body.String(), "API の候補") {
		t.Errorf("candidates of the repository: %s", w.Body.String())
	}
	if w := do(h, "GET", base+"/candidates?repo=", "", nil); strings.Count(w.Body.String(), `"title"`) != 1 || !strings.Contains(w.Body.String(), "全体") {
		t.Errorf("candidates of the project: %s", w.Body.String())
	}
	if w := do(h, "GET", base+"/candidates", "", nil); strings.Count(w.Body.String(), `"title"`) != 2 {
		t.Errorf("all candidates: %s", w.Body.String())
	}
	if w := do(h, "POST", base+"/instruct", `{"text":"ログを直す","repo_id":"`+api.ID+`"}`, jsonCT); w.Code != http.StatusCreated {
		t.Fatalf("instruct: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "POST", base+"/instruct", `{"text":"x","repo_id":"repo_none"}`, jsonCT); w.Code != http.StatusBadRequest {
		t.Errorf("instruct in no repository: %d", w.Code)
	}
	events, _ := st.ListEvents(ctx, 10)
	if len(events) != 1 || events[0].RepoID != api.ID {
		t.Fatalf("events: %+v", events)
	}
	for _, want := range []string{"リポジトリ「api」の中で出されました", `repo: D:\src\api`, "リポジトリの説明: 変えた", "- API の候補（open）", "指示:\nログを直す"} {
		if !strings.Contains(events[0].Body, want) {
			t.Errorf("body lacks %q: %s", want, events[0].Body)
		}
	}
	if strings.Contains(events[0].Body, "全体（open）") {
		t.Errorf("another repository's candidates were listed: %s", events[0].Body)
	}
	if cs, _ := st.ListCandidates(ctx, p.ID, store.OnlyRepo(api.ID)); len(cs) != 2 {
		t.Errorf("the instruction must be listed in its repository: %+v", cs)
	}

	// Moving a candidate to another repository.
	cs, _ := st.ListCandidates(ctx, p.ID, store.OnlyRepo(""))
	if w := do(h, "PUT", "/api/candidates/"+cs[0].ID, `{"title":"全体","body":"","state":"","repo_id":"`+api.ID+`"}`, jsonCT); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"repo_id":"`+api.ID+`"`) {
		t.Errorf("move candidate: %d %s", w.Code, w.Body.String())
	}

	if w := do(h, "GET", base+"/activity?repo="+api.ID, "", nil); w.Code != http.StatusOK {
		t.Errorf("activity: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "GET", base+"/branches?repo="+api.ID, "", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"branches":[]`) {
		t.Errorf("branches: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "DELETE", "/api/repos/"+api.ID, `{}`, jsonCT); w.Code != http.StatusOK {
		t.Errorf("delete: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "GET", base+"/candidates?repo=", "", nil); strings.Count(w.Body.String(), `"title"`) != 3 {
		t.Errorf("after delete the candidates are the project's: %s", w.Body.String())
	}
}

// Each repository has a conversation of its own.
func TestRepoChat(t *testing.T) {
	st, h, _ := chatServer(t)
	ctx := context.Background()
	p, _ := st.SaveProject(ctx, store.Project{Name: "Big"})
	r, err := st.SaveRepo(ctx, store.Repo{ProjectID: p.ID, Path: "/src/api"})
	if err != nil {
		t.Fatal(err)
	}
	url := "/api/projects/" + p.ID + "/chat"
	if w := do(h, "POST", url, `{"text":"API の話","repo_id":"`+r.ID+`"}`, jsonCT); w.Code != http.StatusOK || strings.Count(w.Body.String(), `"who"`) != 2 {
		t.Fatalf("send: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "POST", url, `{"text":"全体の話"}`, jsonCT); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "API の話") {
		t.Fatalf("send: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "GET", url+"?repo="+r.ID, "", nil); strings.Count(w.Body.String(), `"who"`) != 2 || strings.Contains(w.Body.String(), "全体の話") {
		t.Errorf("repository chat: %s", w.Body.String())
	}
	if w := do(h, "GET", url, "", nil); strings.Count(w.Body.String(), `"who"`) != 4 {
		t.Errorf("all chat: %s", w.Body.String())
	}
	if w := do(h, "DELETE", url+"?repo="+r.ID, `{}`, jsonCT); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	if w := do(h, "GET", url, "", nil); strings.Count(w.Body.String(), `"who"`) != 2 {
		t.Errorf("only the repository's conversation must be cleared: %s", w.Body.String())
	}
}
