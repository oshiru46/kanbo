package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

type fakeBranches struct {
	calls []string
	err   error
}

func (f *fakeBranches) Land(_ context.Context, id string) error {
	f.calls = append(f.calls, "merge "+id)
	return f.err
}

func (f *fakeBranches) Discard(_ context.Context, id string) error {
	f.calls = append(f.calls, "discard "+id)
	return f.err
}

func (f *fakeBranches) Resolve(_ context.Context, id string) error {
	f.calls = append(f.calls, "resolve "+id)
	return f.err
}

// The human settles a work branch by task; a refusal comes back with its reason.
func TestSettleBranch(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fb := &fakeBranches{}
	h := (&Server{Store: st, Hub: NewHub(), Wake: func() {}, UI: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Port: "8787", Branches: fb}).Handler()

	if w := do(h, "POST", "/api/tasks/task_1/branch", `{"action":"merge"}`, jsonCT); w.Code != http.StatusOK {
		t.Fatalf("merge: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "POST", "/api/tasks/task_1/branch", `{"action":"discard"}`, jsonCT); w.Code != http.StatusOK {
		t.Fatalf("discard: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "POST", "/api/tasks/task_1/branch", `{"action":"push"}`, jsonCT); w.Code != http.StatusBadRequest {
		t.Errorf("unknown action: %d, want 400", w.Code)
	}
	if w := do(h, "POST", "/api/tasks/task_1/branch", `{"action":"resolve"}`, jsonCT); w.Code != http.StatusOK {
		t.Fatalf("resolve: %d %s", w.Code, w.Body.String())
	}
	if got := strings.Join(fb.calls, ", "); got != "merge task_1, discard task_1, resolve task_1" {
		t.Errorf("calls: %s", got)
	}
	fb.err = errors.New("元のブランチの変更と衝突しました：a.go")
	if w := do(h, "POST", "/api/tasks/task_1/branch", `{"action":"merge"}`, jsonCT); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "衝突") {
		t.Errorf("refusal: %d %s", w.Code, w.Body.String())
	}
	// Without an engine that runs steps there is nothing to settle.
	_, plain := newTestServer(t)
	if w := do(plain, "POST", "/api/tasks/task_1/branch", `{"action":"merge"}`, jsonCT); w.Code != http.StatusBadRequest {
		t.Errorf("no engine: %d, want 400", w.Code)
	}
}

// A restart is only asked for; it is carried out by the program around the server.
func TestRestartEndpoint(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	asked := 0
	h := (&Server{Store: st, Hub: NewHub(), Wake: func() {}, UI: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Port: "8787", Restart: func() { asked++ }}).Handler()
	if w := do(h, "POST", "/api/restart", `{}`, jsonCT); w.Code != http.StatusOK || asked != 1 {
		t.Fatalf("restart: %d %s (asked %d)", w.Code, w.Body.String(), asked)
	}
	_, plain := newTestServer(t)
	if w := do(plain, "POST", "/api/restart", `{}`, jsonCT); w.Code != http.StatusBadRequest {
		t.Errorf("without a restart function: %d, want 400", w.Code)
	}
}

type fakeEnvTester struct{ got store.Environment }

func (f *fakeEnvTester) TestEnvironment(_ context.Context, env store.Environment, _ []llm.Status) []store.EnvCheck {
	f.got = env
	return []store.EnvCheck{{Name: "git", Status: "ok"}, {Name: "エージェント", Status: "fail", Detail: "ログインしていません"}}
}

func TestEnvironmentTestEndpoint(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ft := &fakeEnvTester{}
	h := (&Server{Store: st, Hub: NewHub(), Wake: func() {}, UI: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Port: "8787",
		Agents: &llm.Registry{}, EnvTester: ft}).Handler()
	// The environment in the request is tested as it is; it need not be saved.
	req := httptest.NewRequest("POST", "/api/environments/test", strings.NewReader(`{"name":"x","kind":"local","workdirs":["D:/w"]}`))
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok":false`) || !strings.Contains(rec.Body.String(), "ログインしていません") {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body)
	}
	if len(ft.got.Workdirs) != 1 || ft.got.Workdirs[0] != "D:/w" {
		t.Errorf("tested: %+v", ft.got)
	}
	if envs, _, _ := st.Routing(context.Background()); len(envs) != 0 {
		t.Errorf("testing must not save anything: %+v", envs)
	}
}

func (f *fakeBranches) Revert(_ context.Context, id string) error {
	f.calls = append(f.calls, "revert "+id)
	return f.err
}
