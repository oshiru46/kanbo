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
