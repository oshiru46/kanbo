package browse

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	s, err := Parse([]byte(`{"width":800,"steps":[{"do":"goto","url":"http://x/#/a"},{"do":"click","text":"保存"},{"do":"type","selector":"input","value":"hi"},{"do":"key","key":"Enter"},{"do":"screenshot","name":"after"}]}`))
	if err != nil || s.Width != 800 || len(s.Steps) != 5 || s.Steps[1].Text != "保存" {
		t.Fatalf("got %+v, %v", s, err)
	}
	if s, err := Parse([]byte(`[{"do":"sleep","ms":10}]`)); err != nil || len(s.Steps) != 1 {
		t.Fatalf("bare array: %+v, %v", s, err)
	}
	for _, bad := range []string{
		``, `{"steps":[]}`, `[{"do":"goto"}]`, `[{"do":"fly"}]`, `[{"url":"x"}]`, `[{"do":"click"}]`, `[{"do":"type","value":"x"}]`,
		`[{"do":"key","key":"F13"}]`, `[{"do":"sleep","ms":0}]`, `[{"do":"screenshot","name":"../x"}]`, `[{"do":"wait","selctor":"a"}]`,
		`{"width":-1,"steps":[{"do":"text"}]}`, `[{"do":"wait","text":"a","timeout_ms":999999}]`, `not json`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// A WebSocket round trip through the stdlib-free client, against a tiny server built on the same framing.
func TestWebSocketFraming(t *testing.T) {
	for _, n := range []int{5, 200, 70000} {
		payload := bytes.Repeat([]byte("a"), n)
		a, b := pipePair(t)
		go a.writeFrame(1, payload)
		got, err := b.ReadMessage()
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("n=%d: err=%v len=%d", n, err, len(got))
		}
	}
}

func pipePair(t *testing.T) (*wsConn, *wsConn) {
	t.Helper()
	c1, c2 := netPipe()
	return &wsConn{c: c1, r: bufioReader(c1)}, &wsConn{c: c2, r: bufioReader(c2)}
}

func testBrowser(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("KANBO_TEST_BROWSER"); p != "" {
		return p
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "microsoft-edge", "msedge", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	for _, root := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles")} {
		for _, rel := range []string{`Microsoft\Edge\Application\msedge.exe`, `Google\Chrome\Application\chrome.exe`} {
			if p := filepath.Join(root, rel); root != "" {
				if _, err := os.Stat(p); err == nil {
					return p
				}
			}
		}
	}
	t.Skip("no browser found; set KANBO_TEST_BROWSER to run this")
	return ""
}

const testPage = `<!doctype html><meta charset=utf-8><body><div id=app></div><input id=name>
<script>
setTimeout(function(){
  var b=document.createElement('button');b.textContent='保存';
  b.onclick=function(){document.getElementById('app').textContent='保存しました:'+document.getElementById('name').value};
  document.getElementById('app').appendChild(b);
},300);
</script>`

// The agent's whole point: wait for a late-drawn button, type, click, and see the result.
func TestRunAgainstBrowser(t *testing.T) {
	program := testBrowser(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(testPage))
	}))
	defer srv.Close()
	dir := t.TempDir()
	script := `{"steps":[
	 {"do":"goto","url":"` + srv.URL + `/#/page"},
	 {"do":"wait","text":"保存"},
	 {"do":"type","selector":"#name","value":"太郎"},
	 {"do":"click","text":"保存"},
	 {"do":"wait","text":"保存しました:太郎"},
	 {"do":"text","selector":"#app"},
	 {"do":"screenshot","name":"done"}]}`
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	_ = ctx
	code := Main([]string{"-browser", program, "-out", dir, "-"}, strings.NewReader(script), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, stderr.String(), stdout.String())
	}
	if !strings.Contains(stdout.String(), "text: 保存しました:太郎") {
		t.Errorf("output: %s", stdout.String())
	}
	if fi, err := os.Stat(filepath.Join(dir, "done.png")); err != nil || fi.Size() == 0 {
		t.Errorf("no picture: %v", err)
	}

	// A missing element fails with the step named, and leaves a picture of the page.
	stdout.Reset()
	stderr.Reset()
	code = Main([]string{"-browser", program, "-out", dir, "-"}, strings.NewReader(`[{"do":"goto","url":"`+srv.URL+`"},{"do":"click","selector":"#nope","timeout_ms":500}]`), &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "手順 2 (click selector=#nope)") {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "browse-failed.png")); err != nil {
		t.Errorf("no failure picture: %v", err)
	}
}
