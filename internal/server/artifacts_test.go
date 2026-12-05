package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"kanbo/internal/store"
)

func artifactBody(t *testing.T, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestArtifactEndpoints(t *testing.T) {
	st, h := newTestServer(t)
	ctx := context.Background()
	p, err := st.SaveProject(ctx, store.Project{Name: "Art"})
	if err != nil {
		t.Fatal(err)
	}
	ev, _, _ := st.AddEvent(ctx, "", "手動", "自分", "図を作る", "")
	task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, "図を作る", false, "依頼")
	if err != nil {
		t.Fatal(err)
	}
	css := base64.StdEncoding.EncodeToString([]byte("h1{color:red}"))
	type saved struct {
		Artifact store.Artifact
		Created  bool
		URL      string
	}
	post := func(v map[string]any) (int, saved, string) {
		w := do(h, "POST", "/api/artifacts", artifactBody(t, v), jsonCT)
		var out saved
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out, w.Body.String()
	}

	// Registered by the project's name, with a file and the task it was made in.
	code, first, body := post(map[string]any{"project": "art", "title": "報告", "html": "<h1>one</h1>", "task_id": task.ID,
		"files": []map[string]string{{"path": "css/style.css", "data": css}}})
	if code != http.StatusCreated || !first.Created || first.Artifact.ProjectID != p.ID || first.Artifact.TaskTitle != "図を作る" ||
		len(first.Artifact.Files) != 1 || !strings.HasSuffix(first.URL, "/artifacts/"+first.Artifact.ID+"/index.html") {
		t.Fatalf("register: %d %s", code, body)
	}
	id := first.Artifact.ID
	w := do(h, "GET", "/artifacts/"+id+"/index.html", "", nil)
	if w.Code != 200 || w.Body.String() != "<h1>one</h1>" || !strings.HasPrefix(w.Header().Get("Content-Security-Policy"), "sandbox allow-scripts") ||
		strings.Contains(w.Header().Get("Content-Security-Policy"), "allow-same-origin") || w.Header().Get("X-Content-Type-Options") != "nosniff" ||
		!strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Errorf("serve: %d %q %v", w.Code, w.Body.String(), w.Header())
	}
	if w := do(h, "GET", "/artifacts/"+id+"/", "", nil); w.Code != 200 || w.Body.String() != "<h1>one</h1>" {
		t.Errorf("serve the page without its name: %d", w.Code)
	}
	if w := do(h, "GET", "/artifacts/"+id+"/css/style.css", "", nil); w.Code != 200 || w.Body.String() != "h1{color:red}" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/css") {
		t.Errorf("serve a file: %d %v", w.Code, w.Header())
	}

	// The same title again, by the project's id and without files: replaced, files and all, task kept.
	code, second, body := post(map[string]any{"project": p.ID, "title": "報告", "html": "<h1>two</h1>"})
	if code != http.StatusOK || second.Created || second.Artifact.ID != id || second.Artifact.TaskID != task.ID || len(second.Artifact.Files) != 0 {
		t.Fatalf("overwrite: %d %s", code, body)
	}
	if w := do(h, "GET", "/artifacts/"+id+"/index.html", "", nil); w.Body.String() != "<h1>two</h1>" {
		t.Errorf("not replaced: %q", w.Body.String())
	}
	if w := do(h, "GET", "/artifacts/"+id+"/css/style.css", "", nil); w.Code != 404 {
		t.Errorf("a file of the replaced page is still served: %d", w.Code)
	}
	if code, other, _ := post(map[string]any{"project": "Art", "title": "別の図", "html": "<p>x</p>"}); code != http.StatusCreated || other.Artifact.ID == id {
		t.Fatalf("second artifact: %d", code)
	}

	// Listed newest first, by id or name; the task's detail names its artifacts.
	var list struct{ Artifacts []store.Artifact }
	w = do(h, "GET", "/api/projects/"+p.ID+"/artifacts", "", nil)
	if json.Unmarshal(w.Body.Bytes(), &list); w.Code != 200 || len(list.Artifacts) != 2 || list.Artifacts[0].Title != "別の図" || list.Artifacts[1].ID != id {
		t.Errorf("list: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/api/projects/art/artifacts", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), id) {
		t.Errorf("list by name: %d", w.Code)
	}
	if w := do(h, "GET", "/api/projects/proj_none/artifacts", "", nil); w.Code != 404 {
		t.Errorf("list of an unknown project: %d", w.Code)
	}
	if w := do(h, "GET", "/api/artifacts/"+id, "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "報告") {
		t.Errorf("get: %d", w.Code)
	}
	if w := do(h, "GET", "/api/tasks/"+task.ID, "", nil); !strings.Contains(w.Body.String(), `"artifacts":[{"id":"`+id) {
		t.Errorf("task detail lacks its artifact: %s", w.Body.String())
	}

	// What is not acceptable is refused, and nothing of it is kept.
	big := strings.Repeat("a", store.MaxArtifactHTML+1)
	bigFile := base64.StdEncoding.EncodeToString(make([]byte, store.MaxArtifactFile+1))
	file := func(path, data string) []map[string]string { return []map[string]string{{"path": path, "data": data}} }
	many := []map[string]string{}
	for range store.MaxArtifactFiles + 1 {
		many = append(many, map[string]string{"path": "a.css", "data": css})
	}
	for name, v := range map[string]map[string]any{
		"no project":      {"title": "x", "html": "<p>"},
		"unknown project": {"project": "nope", "title": "x", "html": "<p>"},
		"no title":        {"project": "Art", "html": "<p>"},
		"long title":      {"project": "Art", "title": strings.Repeat("あ", store.MaxArtifactTitle+1), "html": "<p>"},
		"empty page":      {"project": "Art", "title": "x", "html": "  "},
		"unknown task":    {"project": "Art", "title": "x", "html": "<p>", "task_id": "task_none"},
		"page too large":  {"project": "Art", "title": "x", "html": big},
		"file too large":  {"project": "Art", "title": "x", "html": "<p>", "files": file("a.png", bigFile)},
		"too many files":  {"project": "Art", "title": "x", "html": "<p>", "files": many},
		"parent path":     {"project": "Art", "title": "x", "html": "<p>", "files": file("../a.css", css)},
		"inner parent":    {"project": "Art", "title": "x", "html": "<p>", "files": file("a/../../b.css", css)},
		"absolute path":   {"project": "Art", "title": "x", "html": "<p>", "files": file("/etc/a.css", css)},
		"backslash":       {"project": "Art", "title": "x", "html": "<p>", "files": file(`..\a.css`, css)},
		"drive":           {"project": "Art", "title": "x", "html": "<p>", "files": file("C:/a.css", css)},
		"empty segment":   {"project": "Art", "title": "x", "html": "<p>", "files": file("a//b.css", css)},
		"kind of file":    {"project": "Art", "title": "x", "html": "<p>", "files": file("run.exe", css)},
		"the page's name": {"project": "Art", "title": "x", "html": "<p>", "files": file("index.html", css)},
		"twice":           {"project": "Art", "title": "x", "html": "<p>", "files": append(file("a.css", css), file("A.css", css)...)},
		"not base64":      {"project": "Art", "title": "x", "html": "<p>", "files": file("a.css", "%%%")},
	} {
		if code, _, body := post(v); code != http.StatusBadRequest {
			t.Errorf("%s: %d %.200s", name, code, body)
		}
	}
	// Larger than any registration may be: cut off while it is read.
	if w := do(h, "POST", "/api/artifacts", `{"project":"Art","title":"x","html":"`+strings.Repeat("a", maxArtifactBody)+`"}`, jsonCT); w.Code != http.StatusBadRequest {
		t.Errorf("oversized body: %d", w.Code)
	}
	// The same guards as every other request that changes something.
	if w := do(h, "POST", "/api/artifacts", `{"project":"Art","title":"x","html":"<p>"}`, map[string]string{"Content-Type": "application/json", "Origin": "http://evil.example"}); w.Code != http.StatusForbidden {
		t.Errorf("cross origin: %d", w.Code)
	}
	if w := do(h, "POST", "/api/artifacts", `{"project":"Art","title":"x","html":"<p>"}`, map[string]string{"Content-Type": "application/json", "Host": "evil.example:8787"}); w.Code != http.StatusForbidden {
		t.Errorf("rebound host: %d", w.Code)
	}
	if w := do(h, "POST", "/api/artifacts", `project=Art`, map[string]string{"Content-Type": "application/x-www-form-urlencoded"}); w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("form post: %d", w.Code)
	}
	if as, _ := st.ListArtifacts(ctx, p.ID); len(as) != 2 {
		t.Errorf("a refused registration was kept: %d artifacts", len(as))
	}

	// Only what was registered is served.
	for _, name := range []string{"nope.html", "..%2Findex.html", "x.go", "css/style.css"} {
		if w := do(h, "GET", "/artifacts/"+id+"/"+name, "", nil); w.Code != 404 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if w := do(h, "GET", "/artifacts/art_none/index.html", "", nil); w.Code != 404 {
		t.Errorf("unknown artifact: %d", w.Code)
	}

	// Removed: gone from the list, no longer served.
	if w := do(h, "DELETE", "/api/artifacts/"+id, "{}", jsonCT); w.Code != 200 {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, "DELETE", "/api/artifacts/"+id, "{}", jsonCT); w.Code != 404 {
		t.Errorf("delete twice: %d", w.Code)
	}
	if w := do(h, "GET", "/artifacts/"+id+"/index.html", "", nil); w.Code != 404 {
		t.Errorf("served after delete: %d", w.Code)
	}
	// A project takes its artifacts with it.
	if err := st.DeleteProject(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if as, _ := st.ListArtifacts(ctx, p.ID); len(as) != 0 {
		t.Errorf("artifacts outlived their project: %d", len(as))
	}
}
