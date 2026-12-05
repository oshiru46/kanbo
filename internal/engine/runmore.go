package engine

import (
	"context"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"kanbo/internal/store"
)

// What a coding step is given beyond its instructions, and what it may hand back beyond its result:
//
//   - the repository's own rules for agents, where the environment says they may be trusted;
//   - a question for the human: the step stops with it, like it does with commands it asks for, and goes
//     on with the answer;
//   - notes for the later steps of the task, which otherwise start knowing nothing of what was found;
//   - a browser to look at pages with, and a scratch folder whose pictures the human gets to see;
//   - more time: a step that runs out of it is started again from where it was, a few times.

const (
	// A step may ask this many questions in all: enough for a real decision or two, not for handing the
	// thinking back to the human.
	maxStepQuestions = 3
	// A step that runs out of time is started again this often, with what it changed so far kept.
	maxStepResumes = 2
	// How much of a repository's rules, and of a step's notes, is handed on.
	maxGuide = 20000
	maxNotes = 4000
	// The folder in the work folder for what the agent needs but the repository does not: pictures of
	// pages, a browser's profile. It is never committed.
	scratchDir = ".kanbo-scratch"
	// The pictures kept per step, and how large one may be.
	maxShots    = 6
	maxShotSize = 4 << 20
)

// guideFiles are the files a repository keeps its rules for agents in, in the order they are looked for.
var guideFiles = []string{"AGENTS.md", "CLAUDE.md"}

// stepLimit is how long the agent may work on one step in the environment before it is stopped.
func (e *Engine) stepLimit(env store.Environment) time.Duration {
	if env.StepMinutes > 0 {
		return time.Duration(env.StepMinutes) * time.Minute
	}
	return e.CodeTimeout
}

// readFile returns a file on the host.
func (h host) readFile(ctx context.Context, name string) ([]byte, error) {
	if h.local() {
		return os.ReadFile(name)
	}
	return h.command(ctx, "", nil, "cat", "--", name).Output()
}

// join puts a path on the host together.
func (h host) join(elem ...string) string {
	if h.local() {
		return filepath.Join(elem...)
	}
	return path.Join(elem...)
}

// pngs lists the pictures directly in a folder on the host, by name.
func (h host) pngs(ctx context.Context, dir string) []string {
	var names []string
	if h.local() {
		entries, _ := os.ReadDir(dir)
		for _, en := range entries {
			if !en.IsDir() {
				names = append(names, en.Name())
			}
		}
	} else if out, err := h.output(ctx, "ls", "-1", "--", dir); err == nil {
		names = strings.Split(out, "\n")
	}
	var out []string
	for _, n := range names {
		if n = strings.TrimSpace(n); strings.HasSuffix(strings.ToLower(n), ".png") {
			out = append(out, n)
		}
	}
	return out
}

// guide reads the repository's rules for agents from the work folder, when the environment says that this
// repository's rules are the user's own.
func (e *Engine) guide(ctx context.Context, t runTarget, wt string) map[string]string {
	if !t.h.under(ctx, t.root, t.env.GuideRepos) {
		return nil
	}
	for _, name := range guideFiles {
		b, err := t.h.readFile(ctx, t.h.join(wt, name))
		if text := strings.TrimSpace(strings.ToValidUTF8(string(b), "?")); err == nil && text != "" {
			return map[string]string{"file": name, "text": truncate(text, maxGuide)}
		}
	}
	return nil
}

// browsers remembers which browser was found on a host; looking takes a moment in a distribution.
var browsers sync.Map

// findBrowser returns a browser on the host that can render a page without a window, or "". It is a
// variable so that tests need no browser.
var findBrowser = func(ctx context.Context, h host) string {
	if b, ok := browsers.Load(h.distro); ok {
		return b.(string)
	}
	found := ""
	switch {
	case !h.local() || runtime.GOOS != "windows":
		found, _ = h.output(ctx, "sh", "-c", `for b in chromium chromium-browser google-chrome google-chrome-stable microsoft-edge; do command -v "$b" && exit 0; done; exit 0`)
		if i := strings.IndexByte(found, '\n'); i >= 0 {
			found = found[:i]
		}
	default:
		for _, root := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LocalAppData")} {
			for _, rel := range []string{`Microsoft\Edge\Application\msedge.exe`, `Google\Chrome\Application\chrome.exe`} {
				if p := filepath.Join(root, rel); root != "" && found == "" {
					if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
						found = p
					}
				}
			}
		}
	}
	if ctx.Err() == nil {
		browsers.Store(h.distro, found)
	}
	return found
}

// browserIn tells the agent how to look at a page: the browser, and the arguments that make it render one
// page without a window and end by itself.
func browserIn(program, scratch string, h host) map[string]any {
	in := browserBase(program, scratch, h)
	// Clicking and typing need the driver, which is this very executable; it runs where Kanbo runs.
	if exe, err := os.Executable(); err == nil && h.local() {
		in["driver"] = map[string]any{"program": exe, "arguments": []string{"browse", "-browser", program, "-out", scratch}, "script_argument": "- (標準入力) か手順ファイルのパス"}
	}
	return in
}

func browserBase(program, scratch string, h host) map[string]any {
	return map[string]any{
		"program": program,
		// --timeout ends the page load: a page that keeps a connection open would never finish otherwise.
		"arguments":         []string{"--headless=new", "--disable-gpu", "--hide-scrollbars", "--no-first-run", "--user-data-dir=" + h.join(scratch, "browser"), "--window-size=1280,900", "--timeout=8000"},
		"screenshot_option": "--screenshot=" + h.join(scratch, "NAME.png"),
		"dump_option":       "--dump-dom",
	}
}

// collectShots keeps the pictures the agent left in its scratch folder, so the human can look at what it
// saw, and returns their names.
func (e *Engine) collectShots(ctx context.Context, h host, scratch, stepID string) []string {
	if e.ShotsDir == "" {
		return nil
	}
	var kept []string
	for _, name := range h.pngs(ctx, scratch) {
		if len(kept) == maxShots {
			break
		}
		b, err := h.readFile(ctx, h.join(scratch, name))
		if err != nil || len(b) == 0 || len(b) > maxShotSize {
			continue
		}
		dir := filepath.Join(e.ShotsDir, stepID)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return kept
		}
		// Earlier runs of the same step may have left pictures: number them on.
		existing, _ := os.ReadDir(dir)
		safe := strings.Map(func(r rune) rune {
			if r == '-' || r == '_' || r == '.' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
				return r
			}
			return '-'
		}, name)
		file := strconv.Itoa(len(existing)+1) + "-" + safe
		if os.WriteFile(filepath.Join(dir, file), b, 0o644) == nil {
			kept = append(kept, file)
		}
	}
	return kept
}

// answersIn is what the human answered to the step's questions so far.
func answersIn(qs []store.StepQuestion) []map[string]string {
	out := []map[string]string{}
	for _, q := range qs {
		if !q.Answered {
			continue
		}
		a := q.Answer
		if a == "" {
			a = "（回答なし。分かる範囲で、妥当なほうを選んで進めてください）"
		}
		out = append(out, map[string]string{"question": q.Question, "answer": a})
	}
	return out
}

// cleanOptions are the answers offered with a question: a few short ones, or none.
func cleanOptions(options []string) []string {
	out := []string{}
	for _, o := range options {
		if o = truncate(strings.TrimSpace(o), 80); o != "" && len(out) < 4 {
			out = append(out, o)
		}
	}
	return out
}

// artifactsIn tells the agent how to hand an HTML page to Kanbo for the human to look at: this very
// executable, with where Kanbo is, the project the repository belongs to and the task already filled in.
// It is nil where that cannot work: the command runs where Kanbo runs, and reaches it on this machine only.
func (e *Engine) artifactsIn(ctx context.Context, t runTarget, taskID string) any {
	if !t.env.AllowShell || !t.h.local() || e.BaseURL == "" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	projects, err := e.Store.ListProjects(ctx)
	if err != nil {
		slog.Warn("projects", "err", err)
		return nil
	}
	for _, p := range projects {
		if p.Repo != "" && store.Under(t.root, p.Repo) {
			return map[string]any{"program": exe, "project": p.Name,
				"arguments": []string{"artifact", "add", "-url", e.BaseURL, "-project", p.ID, "-task", taskID}}
		}
	}
	return nil
}
