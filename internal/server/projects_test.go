package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"kanbo/internal/store"
)

func TestProjectEndpoints(t *testing.T) {
	st, h := newTestServer(t)
	ctx := context.Background()
	w := do(h, "POST", "/api/projects", `{"name":"Kanbo","repo":"D:\\workspace\\kanbo"}`, jsonCT)
	var made struct {
		Project store.Project `json:"project"`
	}
	if json.Unmarshal(w.Body.Bytes(), &made); w.Code != http.StatusOK || made.Project.ID == "" {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	pid := made.Project.ID
	if w := do(h, "POST", "/api/projects", `{"name":"KANBO"}`, jsonCT); w.Code != http.StatusBadRequest {
		t.Errorf("same name: %d", w.Code)
	}
	w = do(h, "POST", "/api/projects/"+pid+"/candidates", `{"title":"ステップを止める","body":"止める入口がない"}`, jsonCT)
	var added struct {
		Candidate store.Candidate `json:"candidate"`
	}
	if json.Unmarshal(w.Body.Bytes(), &added); w.Code != http.StatusOK || added.Candidate.State != store.CandidateOpen {
		t.Fatalf("candidate: %d %s", w.Code, w.Body.String())
	}
	cid := added.Candidate.ID
	if w := do(h, "GET", "/api/projects", "", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"title":"ステップを止める"`) || !strings.Contains(w.Body.String(), `"environments":[`) {
		t.Errorf("list: %d %s", w.Code, w.Body.String())
	}

	// Starting a candidate makes it a request of the user's own, carrying what the candidate says.
	if w := do(h, "POST", "/api/candidates/"+cid+"/start", `{}`, jsonCT); w.Code != http.StatusOK {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	events, err := st.ListEvents(ctx, 10)
	if err != nil || len(events) != 1 || !events[0].SelfEntered() ||
		!strings.Contains(events[0].Body, "プロジェクト「Kanbo」の候補「ステップを止める」を実装してください。") || !strings.Contains(events[0].Body, "止める入口がない") {
		t.Fatalf("events: %+v %v", events, err)
	}
	if c, _ := st.GetCandidate(ctx, cid); c.State != store.CandidateStarted {
		t.Errorf("candidate: %+v", c)
	}
	if w := do(h, "POST", "/api/candidates/"+cid+"/start", `{}`, jsonCT); w.Code != http.StatusConflict {
		t.Errorf("starting twice: %d", w.Code)
	}
	if w := do(h, "POST", "/api/candidates/cand_none/start", `{}`, jsonCT); w.Code != http.StatusNotFound {
		t.Errorf("unknown candidate: %d", w.Code)
	}
	if w := do(h, "DELETE", "/api/projects/"+pid, `{}`, jsonCT); w.Code != http.StatusOK {
		t.Errorf("delete: %d %s", w.Code, w.Body.String())
	}
}

func TestProjectInstruction(t *testing.T) {
	st, h := newTestServer(t)
	ctx := context.Background()
	p, err := st.SaveProject(ctx, store.Project{Name: "Kanbo", Description: "秘書", Repo: `D:\workspace\kanbo`})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.AddCandidate(ctx, p.ID, "既存の候補", "詳細"); err != nil {
		t.Fatal(err)
	}
	if w := do(h, "POST", "/api/projects/"+p.ID+"/instruct", `{"text":"  "}`, jsonCT); w.Code != http.StatusBadRequest {
		t.Errorf("empty: %d", w.Code)
	}
	if w := do(h, "POST", "/api/projects/proj_none/instruct", `{"text":"x"}`, jsonCT); w.Code != http.StatusNotFound {
		t.Errorf("unknown project: %d", w.Code)
	}
	for i := 0; i < 2; i++ { // the same text twice must not collide
		if w := do(h, "POST", "/api/projects/"+p.ID+"/instruct", `{"text":"ログを直す"}`, jsonCT); w.Code != http.StatusCreated {
			t.Fatalf("instruct: %d %s", w.Code, w.Body.String())
		}
	}
	events, err := st.ListEvents(ctx, 10)
	if err != nil || len(events) != 2 || !events[0].SelfEntered() {
		t.Fatalf("events: %+v %v", events, err)
	}
	for _, want := range []string{"プロジェクト「Kanbo」", `repo: D:\workspace\kanbo`, "説明: 秘書", "- 既存の候補（open）: 詳細", "指示:\nログを直す"} {
		if !strings.Contains(events[0].Body, want) {
			t.Errorf("body lacks %q: %s", want, events[0].Body)
		}
	}
	got, _ := st.GetProject(ctx, p.ID)
	started := 0
	for _, c := range got.Candidates {
		if c.State == store.CandidateStarted {
			started++
		}
	}
	if started != 2 || len(got.Candidates) != 3 {
		t.Errorf("candidates: %+v", got.Candidates)
	}
}

func TestNavAndActivityEndpoints(t *testing.T) {
	_, h := newTestServer(t)
	w := do(h, "POST", "/api/projects", `{"name":"Kanbo","kind":"dev"}`, jsonCT)
	var made struct {
		Project store.Project `json:"project"`
	}
	if json.Unmarshal(w.Body.Bytes(), &made); w.Code != http.StatusOK || made.Project.Kind != "dev" {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	pid := made.Project.ID
	if w := do(h, "POST", "/api/projects", `{"name":"X","kind":"bogus"}`, jsonCT); w.Code != http.StatusBadRequest {
		t.Errorf("bad kind: %d", w.Code)
	}
	if w := do(h, "GET", "/api/projects", "", nil); !strings.Contains(w.Body.String(), `"kinds":[`) {
		t.Errorf("kinds missing: %s", w.Body.String())
	}

	w = do(h, "GET", "/api/nav", "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"p:`+pid+`"`) || !strings.Contains(w.Body.String(), `"id":"g:tasks"`) || strings.Contains(w.Body.String(), `"id":"g:inbox"`) {
		t.Fatalf("nav: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "PUT", "/api/nav/order", `{"items":["p:`+pid+`","g:tasks"]}`, jsonCT); w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), `{"items":[{"id":"p:`+pid+`"`) {
		t.Errorf("order: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/api/nav", "", nil); !strings.HasPrefix(w.Body.String(), `{"items":[{"id":"p:`+pid+`"`) {
		t.Errorf("order not kept: %s", w.Body.String())
	}
	if w := do(h, "PUT", "/api/nav/order", `{"items":["p:nothing"]}`, jsonCT); w.Code != http.StatusBadRequest {
		t.Errorf("unknown item: %d", w.Code)
	}

	if w := do(h, "GET", "/api/projects/"+pid+"/activity", "", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"tasks":[]`) {
		t.Errorf("activity: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/api/projects/proj_none/activity", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown project: %d", w.Code)
	}
}

// An instruction longer than a candidate may be is still listed on its project, cut short there; the
// request itself carries all of it.
func TestLongProjectInstructionIsStillListed(t *testing.T) {
	st, h := newTestServer(t)
	ctx := context.Background()
	p, err := st.SaveProject(ctx, store.Project{Name: "Kanbo"})
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("あ", 6000) + "おわり"
	w := do(h, "POST", "/api/projects/"+p.ID+"/instruct", `{"text":"`+long+`"}`, jsonCT)
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"linked":true`) {
		t.Fatalf("instruct: %d %s", w.Code, w.Body.String()[:min(200, w.Body.Len())])
	}
	events, err := st.ListEvents(ctx, 10)
	if err != nil || len(events) != 1 || !strings.Contains(events[0].Body, long) {
		t.Fatalf("the request must carry the whole text: %d events, %v", len(events), err)
	}
	got, _ := st.GetProject(ctx, p.ID)
	if len(got.Candidates) != 1 || got.Candidates[0].State != store.CandidateStarted {
		t.Fatalf("candidates: %d", len(got.Candidates))
	}
	if body := []rune(got.Candidates[0].Body); len(body) != store.MaxCandidateBody || !strings.HasSuffix(string(body), "…（以下略）") {
		t.Errorf("listed text: %d characters", len(body))
	}
}
