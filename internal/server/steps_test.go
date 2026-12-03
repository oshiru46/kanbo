package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"kanbo/internal/store"
)

// The pictures a step left are listed and served, and nothing else in or around their folder is.
func TestStepShots(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	shots := filepath.Join(t.TempDir(), "shots")
	dir := filepath.Join(shots, "step_abc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"1-top.png": "PNGDATA", "notes.txt": "secret", "bad name.png": "x"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(shots, "outside.png"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := (&Server{Store: st, Hub: NewHub(), Wake: func() {}, UI: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Port: "8787", ShotsDir: shots}).Handler()

	if w := do(h, "GET", "/api/steps/step_abc/shots", "", nil); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"shots":["1-top.png"]}` {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/api/steps/step_abc/shots/1-top.png", "", nil); w.Code != http.StatusOK || w.Body.String() != "PNGDATA" || w.Header().Get("Content-Type") != "image/png" {
		t.Errorf("picture: %d %q %q", w.Code, w.Body.String(), w.Header().Get("Content-Type"))
	}
	for _, path := range []string{"/api/steps/step_abc/shots/notes.txt", "/api/steps/step_abc/shots/..%2Foutside.png", "/api/steps/step_abc/shots/nothing.png",
		"/api/steps/..%2Fshots/shots/outside.png", "/api/steps/step_other/shots/1-top.png", "/api/steps/abc/shots/1-top.png"} {
		if w := do(h, "GET", path, "", nil); w.Code == http.StatusOK {
			t.Errorf("%s must not be served: %q", path, w.Body.String())
		}
	}
	if w := do(h, "GET", "/api/steps/step_none/shots", "", nil); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"shots":[]}` {
		t.Errorf("a step without pictures: %d %s", w.Code, w.Body.String())
	}
}

// Answering is only for a step that waits with a question.
func TestAnswerStepEndpoint(t *testing.T) {
	_, h := newTestServer(t)
	if w := do(h, "POST", "/api/steps/step_none/answer", `{"text":"はい"}`, jsonCT); w.Code != http.StatusNotFound {
		t.Errorf("unknown step: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "POST", "/api/steps/step_none/answer", `{"text":"`+strings.Repeat("あ", 4001)+`"}`, jsonCT); w.Code != http.StatusBadRequest {
		t.Errorf("an answer that is too long: %d", w.Code)
	}
	if w := do(h, "GET", "/api/steps/step_none/questions", "", nil); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"questions":[]}` {
		t.Errorf("questions: %d %s", w.Code, w.Body.String())
	}
}
