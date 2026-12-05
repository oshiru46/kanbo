package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

func newTestServer(t *testing.T) (*store.Store, http.Handler) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	reg := &llm.Registry{}
	reg.Add("claude", "Claude", "claude auth login", fakeBackend{loggedIn: true})
	reg.Add("codex", "Codex", "codex login", nil) // not installed
	s := &Server{Store: st, Hub: NewHub(), Wake: func() {}, UI: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Port: "8787",
		Agents: reg, DefaultTriage: "claude:haiku", DefaultWork: "claude:sonnet"}
	return st, s.Handler()
}

func do(h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://127.0.0.1:8787"+path, strings.NewReader(body))
	for k, v := range headers {
		if k == "Host" {
			r.Host = v
		} else {
			r.Header.Set(k, v)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

var jsonCT = map[string]string{"Content-Type": "application/json"}

func TestAddEventAndGuards(t *testing.T) {
	st, h := newTestServer(t)
	cases := []struct {
		name    string
		body    string
		headers map[string]string
		want    int
	}{
		{"valid", `{"channel":"Teams","from":"田中","text":"お願いします"}`, jsonCT, http.StatusCreated},
		{"empty text", `{"text":"  "}`, jsonCT, http.StatusBadRequest},
		{"broken json", `{"text":`, jsonCT, http.StatusBadRequest},
		// "設計" encoded as Shift_JIS, not UTF-8
		{"not utf-8", "{\"text\":\"\x90\xdd\x8cv\"}", jsonCT, http.StatusBadRequest},
		{"form post", `text=x`, map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, http.StatusUnsupportedMediaType},
		{"cross origin", `{"text":"x"}`, map[string]string{"Content-Type": "application/json", "Origin": "http://evil.example"}, http.StatusForbidden},
		{"same origin", `{"text":"x"}`, map[string]string{"Content-Type": "application/json", "Origin": "http://127.0.0.1:8787"}, http.StatusCreated},
		{"rebound host", `{"text":"x"}`, map[string]string{"Content-Type": "application/json", "Host": "evil.example:8787"}, http.StatusForbidden},
	}
	for _, c := range cases {
		if got := do(h, "POST", "/api/events", c.body, c.headers).Code; got != c.want {
			t.Errorf("%s: status %d, want %d", c.name, got, c.want)
		}
	}
	evs, err := st.ListEvents(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 {
		t.Fatalf("only the 2 accepted requests may be stored, got %d", len(evs))
	}
}

func TestTaskEndpointsReportStateErrors(t *testing.T) {
	st, h := newTestServer(t)
	ctx := context.Background()
	ev, _, _ := st.AddEvent(ctx, "", "手動", "自分", "調べる", "")
	task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, "調べる", false, "依頼")
	if err != nil {
		t.Fatal(err)
	}
	if got := do(h, "GET", "/api/tasks/"+task.ID, "", nil).Code; got != http.StatusOK {
		t.Errorf("get task: %d", got)
	}
	if got := do(h, "GET", "/api/tasks/nope", "", nil).Code; got != http.StatusNotFound {
		t.Errorf("unknown task: %d, want 404", got)
	}
	// A task the secretary has not finished cannot be approved.
	if got := do(h, "POST", "/api/tasks/"+task.ID+"/approve", `{"draft":""}`, jsonCT).Code; got != http.StatusConflict {
		t.Errorf("approve too early: %d, want 409", got)
	}
	if got := do(h, "POST", "/api/events/"+ev.ID+"/promote", `{}`, jsonCT).Code; got != http.StatusConflict {
		t.Errorf("promote an event that is already a task: %d, want 409", got)
	}
	if got := do(h, "GET", "/", "", nil); got.Code != http.StatusOK || got.Body.String() != "ui" {
		t.Errorf("ui not served: %d %q", got.Code, got.Body.String())
	} else if cc := got.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("the ui may be kept by the browser after a redeploy: Cache-Control %q", cc)
	}
}

type fakeBackend struct{ loggedIn bool }

func (fakeBackend) Structured(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, nil
}
func (f fakeBackend) Status(context.Context) (bool, string) { return f.loggedIn, "test" }

func TestAgentsAndSettings(t *testing.T) {
	st, h := newTestServer(t)
	ctx := context.Background()

	var got struct {
		Agents   []llm.Status
		Settings map[string]string
	}
	w := do(h, "GET", "/api/agents", "", nil)
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("agents: %d %v", w.Code, err)
	}
	if len(got.Agents) != 2 || !got.Agents[0].Installed || !got.Agents[0].LoggedIn || got.Agents[1].Installed {
		t.Fatalf("unexpected agent status: %+v", got.Agents)
	}
	if got.Settings["triage_agent"] != "claude:haiku" || got.Settings["work_agent"] != "claude:sonnet" {
		t.Fatalf("defaults not reported: %+v", got.Settings)
	}

	if c := do(h, "PUT", "/api/settings", `{"work_agent":"claude:opus"}`, jsonCT).Code; c != http.StatusOK {
		t.Fatalf("save setting: %d", c)
	}
	if v, _ := st.GetSetting(ctx, "work_agent"); v != "claude:opus" {
		t.Fatalf("setting not stored: %q", v)
	}
	for name, body := range map[string]string{
		"agent that is not installed": `{"work_agent":"codex"}`,
		"unknown agent":               `{"work_agent":"gemini"}`,
		"unknown key":                 `{"port":"claude"}`,
	} {
		if c := do(h, "PUT", "/api/settings", body, jsonCT).Code; c != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, c)
		}
	}
	if v, _ := st.GetSetting(ctx, "work_agent"); v != "claude:opus" {
		t.Fatalf("rejected request changed the setting: %q", v)
	}

	// Per-message choice: accepted when installed, rejected otherwise, and carried onto the task.
	if c := do(h, "POST", "/api/events", `{"text":"x","agent":"codex"}`, jsonCT).Code; c != http.StatusBadRequest {
		t.Errorf("event with an agent that is not installed: %d, want 400", c)
	}
	if c := do(h, "POST", "/api/events", `{"id":"e1","text":"x","agent":"claude:opus"}`, jsonCT).Code; c != http.StatusCreated {
		t.Fatalf("event with agent: %d", c)
	}
	task, _, err := st.CreateTaskFromEvent(ctx, "e1", "x", false, "r")
	if err != nil || task.Agent != "claude:opus" {
		t.Fatalf("agent not carried to the task: %+v %v", task, err)
	}
}

func TestSearchSplitMerge(t *testing.T) {
	st, h := newTestServer(t)
	ctx := context.Background()
	mk := func(body, title string) (store.Event, store.Task) {
		t.Helper()
		ev, _, err := st.AddEvent(ctx, "", "手動", "自分", body, "")
		if err != nil {
			t.Fatal(err)
		}
		task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, title, false, "依頼")
		if err != nil {
			t.Fatal(err)
		}
		return ev, task
	}
	_, a := mk("認証の設計を調べる", "認証の設計")
	evB, b := mk("ログの保存期間を決める", "ログの保存期間")

	w := do(h, "GET", "/api/search?q="+url.QueryEscape("認証"), "", nil)
	var found struct {
		Hits []store.SearchHit `json:"hits"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &found); err != nil || w.Code != http.StatusOK {
		t.Fatalf("search: %d %v", w.Code, err)
	}
	if len(found.Hits) != 1 || found.Hits[0].TaskID != a.ID {
		t.Fatalf("search hits: %+v", found.Hits)
	}
	if w := do(h, "GET", "/api/search?q=", "", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"hits":[]`) {
		t.Errorf("empty search: %d %s", w.Code, w.Body.String())
	}

	post := func(path, body string) int { return do(h, "POST", path, body, jsonCT).Code }
	if got := post("/api/tasks/"+a.ID+"/merge", `{"into":"`+a.ID+`"}`); got != http.StatusConflict {
		t.Errorf("merge into itself: %d, want 409", got)
	}
	if got := post("/api/tasks/"+a.ID+"/merge", `{"into":"nope"}`); got != http.StatusNotFound {
		t.Errorf("merge into unknown: %d, want 404", got)
	}
	if got := post("/api/tasks/"+a.ID+"/split", `{"event_id":"`+evB.ID+`"}`); got != http.StatusNotFound {
		t.Errorf("split a message of another task: %d, want 404", got)
	}
	if got := post("/api/tasks/"+b.ID+"/split", `{"event_id":"`+evB.ID+`"}`); got != http.StatusConflict {
		t.Errorf("split the only message: %d, want 409", got)
	}
	if got := post("/api/tasks/"+b.ID+"/merge", `{"into":"`+a.ID+`"}`); got != http.StatusOK {
		t.Fatalf("merge: %d", got)
	}
	if got := do(h, "GET", "/api/tasks/"+b.ID, "", nil).Code; got != http.StatusNotFound {
		t.Errorf("merged task still exists: %d", got)
	}
	if got := post("/api/tasks/"+a.ID+"/split", `{"event_id":"`+evB.ID+`"}`); got != http.StatusCreated {
		t.Fatalf("split: %d", got)
	}
	if tasks, _ := st.ListTasks(ctx); len(tasks) != 2 {
		t.Errorf("want 2 tasks after split, got %d", len(tasks))
	}
}

func TestDueAndTodoEndpoints(t *testing.T) {
	st, h := newTestServer(t)
	ctx := context.Background()
	ev, _, _ := st.AddEvent(ctx, "", "手動", "自分", "確定申告の準備", "")
	task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, "確定申告の準備", false, "依頼")
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/tasks/" + task.ID
	code := func(method, path, body string) int { return do(h, method, path, body, jsonCT).Code }

	if got := code("PUT", base+"/due", `{"due":"3月15日"}`); got != http.StatusBadRequest {
		t.Errorf("bad date: %d, want 400", got)
	}
	if got := code("PUT", base+"/due", `{"due":"2027-03-08"}`); got != http.StatusOK {
		t.Errorf("set due: %d", got)
	}
	if got := code("PUT", "/api/tasks/nope/due", `{"due":""}`); got != http.StatusNotFound {
		t.Errorf("due of unknown task: %d, want 404", got)
	}
	if got := code("POST", base+"/complete", `{}`); got != http.StatusConflict {
		t.Errorf("complete a task the secretary has not finished: %d, want 409", got)
	}
	if err := st.StartTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveWorkResult(ctx, task.ID, store.WorkResult{Research: "ok", Due: "2027-03-01", UserAction: true}, []string{ev.ID}); err != nil {
		t.Fatal(err)
	}
	if got := code("POST", base+"/approve", `{"draft":""}`); got != http.StatusConflict {
		t.Fatalf("approve without a reply draft: %d, want 409", got)
	}
	got, _ := st.GetTask(ctx, task.ID)
	if got.State != store.TaskTodo || got.Due != "2027-03-08" || got.DueTentative || !got.UserAction {
		t.Fatalf("task: %+v", got)
	}
	if got := code("POST", base+"/complete", `{}`); got != http.StatusOK {
		t.Errorf("complete: %d", got)
	}
	if got := code("POST", base+"/complete", `{}`); got != http.StatusConflict {
		t.Errorf("complete twice: %d, want 409", got)
	}
}

func TestGraphEndpoint(t *testing.T) {
	st, h := newTestServer(t)
	ctx := context.Background()
	ev, _, _ := st.AddEvent(ctx, "", "手動", "自分", "製品を比べる", "")
	task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, "製品の比較", false, "依頼")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Tasks []store.GraphTask `json:"tasks"`
	}
	get := func(path string) {
		t.Helper()
		got.Tasks = nil
		w := do(h, "GET", path, "", nil)
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s: %d %v", path, w.Code, err)
		}
	}
	// A task nobody has worked on yet has no steps and is not in the graph.
	if get("/api/graph"); len(got.Tasks) != 0 {
		t.Fatalf("graph before any work: %+v", got.Tasks)
	}
	if err := st.StartTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	root, err := st.BeginRound(ctx, task.ID, []string{ev.ID})
	if err != nil {
		t.Fatal(err)
	}
	parts := []store.PlanPart{{Key: "a", Title: "製品A", Category: "research"}, {Key: "b", Title: "製品B", Category: "research", Resource: "repo",
		Deps: []store.PlanDep{{Key: "a", Need: store.NeedFinished}}}}
	if err := st.CreatePlan(ctx, root.ID, "research", parts); err != nil {
		t.Fatal(err)
	}
	get("/api/graph")
	if len(got.Tasks) != 1 || got.Tasks[0].Category != "research" || len(got.Tasks[0].Steps) != 4 {
		t.Fatalf("graph: %+v", got.Tasks)
	}
	steps := got.Tasks[0].Steps
	if steps[0].Kind != store.StepPlan || steps[1].State != store.StepQueued || steps[2].State != store.StepPending ||
		steps[2].Resource != "repo" || len(steps[2].Depends) != 1 || steps[2].Depends[0].Need != store.NeedFinished || steps[3].Kind != store.StepFinal {
		t.Fatalf("steps: %+v", steps)
	}
	// The task belongs to no project: the graph of a project leaves it out.
	if get("/api/graph?project=proj_none&all=1"); len(got.Tasks) != 0 {
		t.Fatalf("graph of a project: %+v", got.Tasks)
	}
}

type fakeNotifier struct{ sent []string }

func (f *fakeNotifier) Notify(_ context.Context, title, body, url string) error {
	f.sent = append(f.sent, title+"|"+url)
	return nil
}

func TestNotificationSettings(t *testing.T) {
	st, _ := newTestServer(t)
	reg := &llm.Registry{}
	reg.Add("claude", "Claude", "claude auth login", fakeBackend{loggedIn: true})
	fake := &fakeNotifier{}
	mk := func(n *fakeNotifier) http.Handler {
		s := &Server{Store: st, Hub: NewHub(), Wake: func() {}, UI: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Port: "8787",
			Agents: reg, DefaultTriage: "claude:haiku", DefaultWork: "claude:sonnet"}
		if n != nil {
			s.Notifier = n
		}
		return s.Handler()
	}
	h := mk(fake)
	if w := do(h, "GET", "/api/agents", "", nil); !strings.Contains(w.Body.String(), `"notifications":"on"`) || !strings.Contains(w.Body.String(), `"can_notify":true`) {
		t.Fatalf("defaults: %s", w.Body.String())
	}
	if got := do(h, "PUT", "/api/settings", `{"notifications":"maybe"}`, jsonCT).Code; got != http.StatusBadRequest {
		t.Errorf("bad value: %d, want 400", got)
	}
	if w := do(h, "PUT", "/api/settings", `{"notifications":"off"}`, jsonCT); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"notifications":"off"`) {
		t.Errorf("turn off: %d %s", w.Code, w.Body.String())
	}
	if got := do(h, "POST", "/api/notifications/test", `{}`, jsonCT).Code; got != http.StatusOK || len(fake.sent) != 1 ||
		fake.sent[0] != "Kanbo：テスト通知|http://127.0.0.1:8787/" {
		t.Errorf("test notification: %d %v", got, fake.sent)
	}
	// Where desktop notifications are not available, the UI is told and the test endpoint says so.
	none := mk(nil)
	if w := do(none, "GET", "/api/agents", "", nil); !strings.Contains(w.Body.String(), `"can_notify":false`) {
		t.Errorf("can_notify without a notifier: %s", w.Body.String())
	}
	if got := do(none, "POST", "/api/notifications/test", `{}`, jsonCT).Code; got != http.StatusNotImplemented {
		t.Errorf("test without a notifier: %d, want 501", got)
	}
}
