package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveArtifact(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	os.MkdirAll(filepath.Join(root, "sub"), 0o755)
	os.MkdirAll(filepath.Join(root, "node_modules"), 0o755)
	os.WriteFile(filepath.Join(root, "sub", "a.html"), []byte("<p>a</p>"), 0o644)
	os.WriteFile(filepath.Join(root, "node_modules", "x.html"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "notes.go"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(base, "secret.html"), []byte("secret"), 0o644)
	if _, err := resolveArtifact(root, "sub/a.html"); err != nil {
		t.Errorf("valid: %v", err)
	}
	for _, rel := range []string{"../secret.html", "sub/../../secret.html", "/etc/passwd", filepath.Join(base, "secret.html"), `..\secret.html`, "C:/x.html", "node_modules/x.html", "notes.go", "", "sub//a.html"} {
		if _, err := resolveArtifact(root, rel); err == nil {
			t.Errorf("%q was accepted", rel)
		}
	}
	if err := os.Symlink(filepath.Join(base, "secret.html"), filepath.Join(root, "link.html")); err == nil {
		if _, err := resolveArtifact(root, "link.html"); err == nil {
			t.Error("symlink out of the repo was accepted")
		}
	} else {
		t.Logf("symlink not available: %v", err)
	}
}

func TestArtifactEndpoints(t *testing.T) {
	_, h := newTestServer(t)
	repo := t.TempDir()
	os.WriteFile(filepath.Join(repo, "index.html"), []byte("<h1>hi</h1>"), 0o644)
	os.WriteFile(filepath.Join(repo, "x.go"), []byte("package x"), 0o644)
	body := `{"name":"Art","repo":` + strings.ReplaceAll(`"`+repo+`"`, `\`, `\\`) + `}`
	w := do(h, "POST", "/api/projects", body, jsonCT)
	if w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	i := strings.Index(w.Body.String(), `"id":"`) + 6
	pid := w.Body.String()[i : i+strings.Index(w.Body.String()[i:], `"`)]
	if w := do(h, "GET", "/api/projects/"+pid+"/artifacts", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "index.html") || strings.Contains(w.Body.String(), "x.go") {
		t.Errorf("list: %d %s", w.Code, w.Body.String())
	}
	w = do(h, "GET", "/artifacts/"+pid+"/index.html", "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "<h1>") || !strings.HasPrefix(w.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("serve: %d %v", w.Code, w.Header())
	}
	for _, p := range []string{"x.go", "..%2Findex.html", "nope.html"} {
		if w := do(h, "GET", "/artifacts/"+pid+"/"+p, "", nil); w.Code == 200 {
			t.Errorf("%s served", p)
		}
	}
	if w := do(h, "GET", "/artifacts/proj_none/index.html", "", nil); w.Code != 404 {
		t.Errorf("unknown project: %d", w.Code)
	}
}
