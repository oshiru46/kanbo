package engine

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

// The tests here run inside a real WSL distribution. They are skipped unless KANBO_TEST_WSL names one:
//
//	$env:KANBO_TEST_WSL = "Ubuntu"; go test ./internal/engine -run WSL
func wslHost(t *testing.T) host {
	t.Helper()
	distro := os.Getenv("KANBO_TEST_WSL")
	if distro == "" {
		t.Skip("KANBO_TEST_WSL is not set")
	}
	if _, err := exec.LookPath("wsl.exe"); err != nil {
		t.Skip("wsl.exe is not installed")
	}
	return host{distro: distro}
}

// wslRepo makes a git repository with one commit inside the distribution and returns the folder above it
// and the repository.
func wslRepo(t *testing.T, h host) (parent, repo string) {
	t.Helper()
	ctx := context.Background()
	parent, err := h.output(ctx, "mktemp", "-d", "/tmp/kanbo-test-XXXXXX")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.removeAll(ctx, parent) })
	repo = parent + "/repo"
	script := `set -e; mkdir "$1"; cd "$1"; git init -q; git config user.name Test; git config user.email test@example.invalid
echo hello > README.md; git add -A; git -c commit.gpgsign=false commit -q --no-verify -m first`
	if out, err := h.command(ctx, "", nil, "sh", "-c", script, "sh", repo).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return parent, repo
}

func TestWSLHost(t *testing.T) {
	h := wslHost(t)
	ctx := context.Background()
	parent, repo := wslRepo(t, h)

	if !h.isDir(ctx, repo) || h.isDir(ctx, repo+"/README.md") || h.isDir(ctx, repo+"/missing") {
		t.Error("isDir")
	}
	if got, err := h.git(ctx, repo, "rev-parse", "--show-toplevel"); err != nil || got != repo {
		t.Errorf("git: %q %v", got, err)
	}
	if _, err := h.git(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/nope"); err == nil {
		t.Error("a failing git command must be an error")
	}
	// A link inside an allowed folder must not lead out of it, and names are told apart exactly.
	if err := h.command(ctx, "", nil, "ln", "-s", "/etc", repo+"/out").Run(); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{repo: true, repo + "/sub/dir": true, parent: true, repo + "/out": false, parent + "x": false,
		strings.ToUpper(repo): false, "/": false, `C:\repo`: false, "repo": false} {
		if got := h.under(ctx, p, []string{" ", `D:\workspace`, parent}); got != want {
			t.Errorf("under(%q) = %v", p, got)
		}
	}
	if h.under(ctx, repo, nil) {
		t.Error("nothing is under no folders")
	}
	if exists, isDir, repos := h.folder(ctx, parent); !exists || !isDir || repos != 1 {
		t.Errorf("folder(parent): %v %v %d", exists, isDir, repos)
	}
	if exists, isDir, _ := h.folder(ctx, repo+"/README.md"); !exists || isDir {
		t.Error("folder(file)")
	}
	if exists, _, _ := h.folder(ctx, repo+"/missing"); exists {
		t.Error("folder(missing)")
	}

	// Commands run through bash in the folder, see the variables they are given, and report how they ended.
	out, code := h.runCommand(ctx, repo, `echo "$PWD|$KANBO_URL|日本語 'q' \"d\""; exit 3`, "KANBO_URL=http://127.0.0.1:1")
	if want := repo + `|http://127.0.0.1:1|日本語 'q' "d"`; out != want || code != 3 {
		t.Errorf("runCommand: %q, exit %d", out, code)
	}

	wt, err := h.workDir(ctx, `C:\ignored`, "step_x")
	if err != nil || !strings.HasPrefix(wt, "/") || !strings.HasSuffix(wt, "/.kanbo/worktrees/step_x") {
		t.Errorf("workDir: %q %v", wt, err)
	}
	dir, read, remove, err := h.scratch(ctx, "a.txt", "token\n")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := read("a.txt"); err != nil || got != "token" {
		t.Errorf("scratch: %q %v", got, err)
	}
	if remove(); h.isDir(ctx, dir) {
		t.Error("the scratch folder must be gone")
	}
}

// wslCoder stands in for an agent working inside the distribution: it writes a file into the folder it is
// sent to, there.
type wslCoder struct {
	h     host
	calls []llm.CodeRequest
}

func (c *wslCoder) CanCode(string) bool { return true }

func (c *wslCoder) Code(ctx context.Context, req llm.CodeRequest) (llm.Response, error) {
	c.calls = append(c.calls, req)
	if err := c.h.command(ctx, req.Dir, nil, "sh", "-c", "echo memo > NOTES.md").Run(); err != nil {
		return llm.Response{}, err
	}
	b, _ := json.Marshal(partReply("NOTES.md を足しました", true))
	return llm.Response{JSON: b}, nil
}

// A coding step routed to a WSL environment runs inside the distribution: the worktree, the commit and the
// merge all happen there.
func TestCodingStepRunsInWSL(t *testing.T) {
	wsl := wslHost(t)
	ctx := context.Background()
	parent, repo := wslRepo(t, wsl)

	out := workOut("READMEの隣にメモを足す方針", "", "")
	out["category"], out["repo"], out["title"] = "coding", repo, "メモを足す"
	h := newHarness(t, triageTask("メモを足す"), out, workOut("メモを足しました", "", ""))
	coder := &wslCoder{h: wsl}
	h.eng.Coder, h.eng.WorkRoot = coder, t.TempDir()
	if _, err := h.st.SaveEnvironment(ctx, store.Environment{Name: "WSL", Kind: store.EnvWSL, Target: wsl.distro, Workdirs: []string{parent},
		MaxParallel: 1, Enabled: true, Default: true}); err != nil {
		t.Fatal(err)
	}
	h.add("リポジトリにメモを足して")
	h.drainAll()
	steps := h.steps()
	if len(steps) != 3 || steps[1].State != store.StepApproval {
		t.Fatalf("the run must wait for approval: %s", stepSummary(steps))
	}
	if err := h.st.DecideStep(ctx, steps[1].ID, true); err != nil {
		t.Fatal(err)
	}
	h.drainAll()

	steps = h.steps()
	run := steps[1]
	if run.State != store.StepDone || run.Branch != "kanbo/"+run.TaskID || !strings.Contains(run.Diff, "NOTES.md") || run.Landed != store.LandMerged {
		t.Fatalf("run: %+v", run)
	}
	if len(coder.calls) != 1 || coder.calls[0].Distro != wsl.distro || !strings.HasSuffix(coder.calls[0].Dir, "/.kanbo/worktrees/"+run.ID) {
		t.Fatalf("coder calls: %+v", coder.calls)
	}
	if !strings.Contains(coder.calls[0].Input, `"command_shell":"bash"`) {
		t.Errorf("the agent must be told its commands run in bash: %s", coder.calls[0].Input)
	}
	// The change is in the checkout inside the distribution, and the work branch and the worktree are gone.
	if got, err := wsl.output(ctx, "cat", repo+"/NOTES.md"); err != nil || got != "memo" {
		t.Errorf("file in the checkout: %q %v", got, err)
	}
	if out, _ := wsl.git(ctx, repo, "branch", "--list", "kanbo/*"); out != "" {
		t.Errorf("the work branch must be gone: %q", out)
	}
	if wsl.isDir(ctx, coder.calls[0].Dir) {
		t.Error("the worktree must be gone")
	}
}
