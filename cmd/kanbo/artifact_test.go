package main

import (
	"bytes"
	"context"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"kanbo/internal/llm"
	"kanbo/internal/server"
	"kanbo/internal/store"
)

// The command against a real server: registered, replaced, listed, removed.
func TestArtifactCommand(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	p, err := st.SaveProject(ctx, store.Project{Name: "Demo"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(nil)
	_, port, _ := net.SplitHostPort(ts.Listener.Addr().String())
	ts.Config.Handler = (&server.Server{Store: st, Hub: server.NewHub(), Wake: func() {}, UI: fstest.MapFS{}, Port: port, Agents: &llm.Registry{}}).Handler()
	ts.Start()
	t.Cleanup(ts.Close)

	dir := t.TempDir()
	page := filepath.Join(dir, "report.html")
	os.WriteFile(page, []byte(`<link rel="stylesheet" href="css/a.css"><h1>こんにちは</h1>`), 0o644)
	os.MkdirAll(filepath.Join(dir, "css"), 0o755)
	os.WriteFile(filepath.Join(dir, "css", "a.css"), []byte("h1{}"), 0o644)
	outside := filepath.Join(t.TempDir(), "b.css")
	os.WriteFile(outside, []byte("x"), 0o644)

	run := func(stdin string, args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := artifactMain(args, strings.NewReader(stdin), &out, &errOut)
		return code, out.String(), errOut.String()
	}
	// Options before and after the file name.
	code, out, errOut := run("", "add", "-url", ts.URL, "-project", "demo", page, "-title", "報告", "-file", filepath.Join(dir, "css", "a.css"))
	if code != 0 || !strings.Contains(out, "登録しました") {
		t.Fatalf("add: %d %s %s", code, out, errOut)
	}
	as, _ := st.ListArtifacts(ctx, p.ID)
	if len(as) != 1 || as[0].Title != "報告" || len(as[0].Files) != 1 || as[0].Files[0] != "css/a.css" {
		t.Fatalf("stored: %+v", as)
	}
	if data, _, _ := st.ArtifactContent(ctx, as[0].ID, store.ArtifactIndex); !strings.Contains(string(data), "<h1>こんにちは</h1>") {
		t.Errorf("page: %q", data)
	}
	// From standard input, the same title: replaced.
	if code, out, errOut := run("<p>new</p>", "add", "-url", ts.URL, "-project", p.ID, "-title", "報告", "-"); code != 0 || !strings.Contains(out, "更新しました") {
		t.Fatalf("replace: %d %s %s", code, out, errOut)
	}
	if data, _, _ := st.ArtifactContent(ctx, as[0].ID, store.ArtifactIndex); string(data) != "<p>new</p>" {
		t.Errorf("not replaced: %q", data)
	}
	if code, out, _ := run("", "list", "-url", ts.URL, "-project", "Demo"); code != 0 || !strings.Contains(out, as[0].ID) || !strings.Contains(out, "報告") {
		t.Errorf("list: %d %s", code, out)
	}
	// What cannot be registered ends with an error and what Kanbo said.
	if code, _, errOut := run("<p>", "add", "-url", ts.URL, "-project", "nope", "-title", "x", "-"); code != 1 || !strings.Contains(errOut, "nope") {
		t.Errorf("unknown project: %d %s", code, errOut)
	}
	if code, _, errOut := run("", "add", "-url", ts.URL, "-project", "Demo", "-title", "x", "-file", outside, page); code != 1 || !strings.Contains(errOut, "inside") {
		t.Errorf("file outside the page's folder: %d %s", code, errOut)
	}
	if code, _, _ := run("", "add", "-url", ts.URL, "-project", "Demo", page); code != 2 {
		t.Errorf("no title: %d", code)
	}
	if code, _, _ := run("<p>", "add", "-url", "http://127.0.0.1:1", "-project", "Demo", "-title", "x", "-"); code != 1 {
		t.Errorf("no Kanbo there: %d", code)
	}
	if code, _, errOut := run("", "rm", "-url", ts.URL, as[0].ID); code != 0 {
		t.Fatalf("rm: %d %s", code, errOut)
	}
	if as, _ := st.ListArtifacts(ctx, p.ID); len(as) != 0 {
		t.Errorf("still there: %+v", as)
	}
}
