package server

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

// chatServer is a server whose chat answers every message with an echo, and fails on "fail".
func chatServer(t *testing.T) (*store.Store, http.Handler, *Server) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := &Server{Store: st, Hub: NewHub(), Wake: func() {}, UI: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Port: "8787",
		Agents: &llm.Registry{}}
	s.Chat = func(ctx context.Context, id, repoID, text string) (store.ChatMessage, error) {
		if _, err := st.AddRepoChatMessage(ctx, id, repoID, store.ChatHuman, text); err != nil {
			return store.ChatMessage{}, err
		}
		if text == "fail" {
			return store.ChatMessage{}, errors.New("model down")
		}
		return st.AddRepoChatMessage(ctx, id, repoID, store.ChatSecretary, "返答："+text)
	}
	return st, s.Handler(), s
}

func TestProjectChatEndpoints(t *testing.T) {
	st, h, _ := chatServer(t)
	p, _ := st.SaveProject(context.Background(), store.Project{Name: "Kanbo"})
	url := "/api/projects/" + p.ID + "/chat"

	if w := do(h, "POST", url, `{"text":"やあ"}`, jsonCT); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"text":"返答：やあ"`) {
		t.Fatalf("send: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "POST", url, `{"text":"fail"}`, jsonCT); w.Code != http.StatusInternalServerError {
		t.Errorf("failure: %d", w.Code)
	}
	if w := do(h, "GET", url, "", nil); w.Code != http.StatusOK || strings.Count(w.Body.String(), `"who"`) != 3 {
		t.Errorf("list: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/api/projects/proj_none/chat", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown: %d", w.Code)
	}
	if w := do(h, "DELETE", url, `{}`, jsonCT); w.Code != http.StatusOK {
		t.Errorf("clear: %d", w.Code)
	}
	if w := do(h, "GET", url, "", nil); strings.Contains(w.Body.String(), `"who"`) {
		t.Errorf("after clear: %s", w.Body.String())
	}
}
