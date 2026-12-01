package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"kanbo/internal/store"
)

func newTestServer(t *testing.T) (*store.Store, http.Handler) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := &Server{Store: st, Hub: NewHub(), Wake: func() {}, UI: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Port: "8787"}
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
	ev, _, _ := st.AddEvent(ctx, "", "手動", "自分", "調べる")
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
	}
}
