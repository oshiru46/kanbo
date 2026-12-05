package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// `kanbo artifact` hands an HTML page to the running Kanbo, which keeps it and shows it in the project's
// screen. It is a thin client of the server's API (see internal/server/artifacts.go), meant for the agent
// working on a step: Kanbo tells it the command with the project and the task already filled in.

const artifactUsage = `usage:
  kanbo artifact add  -project NAME -title TITLE [-task ID] [-file PATH]... FILE.html|-
  kanbo artifact list -project NAME
  kanbo artifact rm   ID

  -url URL   the running Kanbo (default: $KANBO_URL, or http://127.0.0.1:8787)
  -file PATH a file the page needs (css, js, a picture), inside the page's folder; may be repeated

add registers the page (- reads it from standard input). Registering a title the project already has
replaces that page.`

type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

// artifactMain is `kanbo artifact`; it returns the exit code.
func artifactMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, artifactUsage)
		return 2
	}
	fs := flag.NewFlagSet("artifact "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, artifactUsage) }
	base := os.Getenv("KANBO_URL")
	if base == "" {
		base = "http://127.0.0.1:8787"
	}
	fs.StringVar(&base, "url", base, "the running Kanbo")
	project := fs.String("project", os.Getenv("KANBO_PROJECT"), "the project's name or id")
	title := fs.String("title", "", "the page's title")
	task := fs.String("task", os.Getenv("KANBO_TASK"), "the task the page was made in")
	var files stringList
	fs.Var(&files, "file", "a file the page needs; may be repeated")
	// Options may come after the file name too.
	var rest []string
	for left := args[1:]; ; {
		if err := fs.Parse(left); err != nil {
			return 2
		}
		if fs.NArg() == 0 {
			break
		}
		rest, left = append(rest, fs.Arg(0)), fs.Args()[1:]
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "kanbo artifact:", err)
		return 1
	}
	base = strings.TrimRight(base, "/")
	switch args[0] {
	case "add":
		if len(rest) != 1 || *project == "" || *title == "" {
			fmt.Fprintln(stderr, artifactUsage)
			return 2
		}
		body, err := artifactBody(rest[0], *project, *title, *task, files, stdin)
		if err != nil {
			return fail(err)
		}
		var out struct {
			Artifact struct{ ID, Title string }
			Created  bool
			URL      string
		}
		if err := artifactCall(http.MethodPost, base+"/api/artifacts", body, &out); err != nil {
			return fail(err)
		}
		did := "登録しました"
		if !out.Created {
			did = "更新しました（同じタイトルのものを置き換えました）"
		}
		fmt.Fprintf(stdout, "%s：%s\nid: %s\n%s\n", did, out.Artifact.Title, out.Artifact.ID, out.URL)
	case "list":
		if len(rest) != 0 || *project == "" {
			fmt.Fprintln(stderr, artifactUsage)
			return 2
		}
		var out struct {
			Artifacts []struct {
				ID, Title string
				UpdatedAt int64 `json:"updated_at"`
			}
		}
		if err := artifactCall(http.MethodGet, base+"/api/projects/"+url.PathEscape(*project)+"/artifacts", nil, &out); err != nil {
			return fail(err)
		}
		for _, a := range out.Artifacts {
			fmt.Fprintf(stdout, "%s\t%s\t%s\n", a.ID, time.UnixMilli(a.UpdatedAt).Format("2006-01-02 15:04"), a.Title)
		}
	case "rm":
		if len(rest) != 1 {
			fmt.Fprintln(stderr, artifactUsage)
			return 2
		}
		if err := artifactCall(http.MethodDelete, base+"/api/artifacts/"+url.PathEscape(rest[0]), []byte("{}"), nil); err != nil {
			return fail(err)
		}
		fmt.Fprintln(stdout, "削除しました："+rest[0])
	default:
		fmt.Fprintln(stderr, artifactUsage)
		return 2
	}
	return 0
}

// artifactBody reads the page and the files that go with it, and makes the request that registers them.
// A file is registered under its path from the page's folder (the current folder, for a page from
// standard input), which is how the page refers to it.
func artifactBody(page, project, title, task string, files []string, stdin io.Reader) ([]byte, error) {
	var html []byte
	var err error
	dir := "."
	if page == "-" {
		html, err = io.ReadAll(stdin)
	} else {
		html, err = os.ReadFile(page)
		dir = filepath.Dir(page)
	}
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(html) {
		return nil, fmt.Errorf("the page must be UTF-8")
	}
	type file struct {
		Path string `json:"path"`
		Data string `json:"data"`
	}
	in := struct {
		Project string `json:"project"`
		Title   string `json:"title"`
		HTML    string `json:"html"`
		TaskID  string `json:"task_id"`
		Files   []file `json:"files"`
	}{project, title, string(html), task, []file{}}
	if dir, err = filepath.Abs(dir); err != nil {
		return nil, err
	}
	for _, name := range files {
		full, err := filepath.Abs(name)
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(dir, full)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return nil, fmt.Errorf("-file %s: must be inside the page's folder (%s)", name, dir)
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return nil, err
		}
		in.Files = append(in.Files, file{filepath.ToSlash(rel), base64.StdEncoding.EncodeToString(data)})
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // "<" as six bytes each would make a page several times its size
	if err := enc.Encode(in); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// artifactCall makes one request to Kanbo and reads its answer into out. What Kanbo says is wrong is the error.
func artifactCall(method, target string, body []byte, out any) error {
	req, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return fmt.Errorf("Kanbo に届きません（%s）: %w", target, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct{ Error string }
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return fmt.Errorf("%s: %s", resp.Status, e.Error)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}
