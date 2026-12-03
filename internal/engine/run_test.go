package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

// fakeCoder stands in for an agent that changes files: it writes the given files into the folder it is sent to.
type fakeCoder struct {
	files map[string]string
	calls []llm.CodeRequest
	// during runs while the agent is working: what the user does to the repository meanwhile.
	during func()
	// fail makes the agent report that it did not reach the goal.
	fail bool
	// asks are the commands the agent asks Kanbo to run, per call; later is what it writes once it goes on.
	asks  [][]askedCommand
	later map[string]string
	// extra is added to what the agent answers, per call: a question, notes.
	extra []m
	// hang makes the agent work until its time is up, on the calls named.
	hang map[int]bool
}

func (f *fakeCoder) CanCode(string) bool { return true }

func (f *fakeCoder) Code(ctx context.Context, req llm.CodeRequest) (llm.Response, error) {
	f.calls = append(f.calls, req)
	files := f.files
	if len(f.calls) > 1 && f.later != nil {
		files = f.later
	}
	for name, text := range files {
		os.MkdirAll(filepath.Dir(filepath.Join(req.Dir, name)), 0o755)
		if err := os.WriteFile(filepath.Join(req.Dir, name), []byte(text), 0o644); err != nil {
			return llm.Response{}, err
		}
	}
	if req.Progress != nil {
		req.Progress("Write NOTES.md")
	}
	if f.during != nil {
		f.during()
	}
	if f.hang[len(f.calls)-1] {
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
	reply := partReply("NOTES.md を足しました", !f.fail)
	if n := len(f.calls) - 1; n < len(f.extra) {
		for k, v := range f.extra[n] {
			reply[k] = v
		}
	}
	if n := len(f.calls) - 1; n < len(f.asks) {
		reply["commands"] = f.asks[n]
	}
	b, _ := json.Marshal(reply)
	return llm.Response{JSON: b}, nil
}

// newRepo makes a git repository with one commit and returns its folder.
func newRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The tests compare file contents byte for byte, so git must not convert line endings (Git for Windows
	// does by default).
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.name", "Test"}, {"config", "user.email", "test@example.invalid"},
		{"config", "core.autocrlf", "false"},
		{"add", "-A"}, {"-c", "commit.gpgsign=false", "commit", "-q", "--no-verify", "-m", "first"}} {
		if _, err := git(context.Background(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// codingHarness sets up one coding request about repo, answered without a plan, and an environment for it.
func codingHarness(t *testing.T, repo string, env store.Environment, replies ...any) (*harness, *fakeCoder, store.Environment) {
	t.Helper()
	out := workOut("READMEの隣にメモを足す方針", "", "")
	out["category"], out["repo"], out["title"] = "coding", repo, "メモを足す"
	h := newHarness(t, append([]any{triageTask("メモを足す"), out}, replies...)...)
	coder := &fakeCoder{files: map[string]string{"NOTES.md": "memo\n"}}
	h.eng.Coder, h.eng.WorkRoot = coder, filepath.Join(t.TempDir(), "worktrees")
	env.Name, env.Kind, env.MaxParallel, env.Enabled, env.Default = "このPC", store.EnvLocal, 1, true, true
	saved, err := h.st.SaveEnvironment(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	return h, coder, saved
}

// A coding step that can run waits for the human, then changes files on a work branch; when the task's
// parts are done, the branch is taken into the user's branch and removed.
func TestCodingStepRunsAfterApproval(t *testing.T) {
	repo := newRepo(t)
	h, coder, _ := codingHarness(t, repo, store.Environment{Workdirs: []string{filepath.Dir(repo)}}, workOut("メモを足しました", "", ""))
	ctx := context.Background()
	h.add("リポジトリにメモを足して")
	h.drainAll()

	steps := h.steps()
	if len(steps) != 3 || steps[1].State != store.StepApproval || len(coder.calls) != 0 {
		t.Fatalf("the run must wait for approval: %s (coder calls: %d)", stepSummary(steps), len(coder.calls))
	}
	waiting, err := h.st.ListWaitingSteps(ctx)
	if err != nil || len(waiting) != 1 || waiting[0].EnvName != "このPC" || waiting[0].WillPush || waiting[0].AllowShell {
		t.Fatalf("waiting: %+v %v", waiting, err)
	}
	if err := h.st.DecideStep(ctx, steps[1].ID, true); err != nil {
		t.Fatal(err)
	}
	if err := h.st.DecideStep(ctx, steps[1].ID, true); !errors.Is(err, store.ErrBadState) {
		t.Errorf("deciding twice: %v", err)
	}
	h.drainAll()

	steps = h.steps()
	run := steps[1]
	branch := "kanbo/" + run.TaskID
	if run.State != store.StepDone || run.Branch != branch || !strings.Contains(run.Diff, "NOTES.md") || !strings.Contains(run.Result, branch) {
		t.Fatalf("run: %+v", run)
	}
	if len(coder.calls) != 1 || coder.calls[0].AllowShell || !strings.HasPrefix(coder.calls[0].Dir, h.eng.WorkRoot) {
		t.Fatalf("coder calls: %+v", coder.calls)
	}
	// The change was taken in: it is in the user's checkout, and the work branch and the worktree are gone.
	if got, err := os.ReadFile(filepath.Join(repo, "NOTES.md")); err != nil || string(got) != "memo\n" {
		t.Errorf("file in the checkout: %q %v", got, err)
	}
	if out, _ := git(ctx, repo, "branch", "--list", "kanbo/*"); out != "" || run.Landed != store.LandMerged {
		t.Errorf("the work branch must be gone: %q, landed %q (%s)", out, run.Landed, run.LandNote)
	}
	if in := h.llm.calls[len(h.llm.calls)-1].Input; !strings.Contains(in, "に取り込みました") {
		t.Errorf("the answer must be told that the change was taken in: %s", in)
	}
	if _, err := os.Stat(coder.calls[0].Dir); !os.IsNotExist(err) {
		t.Errorf("the worktree was left behind: %v", err)
	}
	if log, err := h.st.ListStepLog(ctx, run.ID); err != nil || len(log) != 3 || log[1].Text != "Write NOTES.md" {
		t.Errorf("run log: %+v %v", log, err)
	}
	if steps[2].State != store.StepDone || h.onlyTask().State == store.TaskRunning {
		t.Errorf("the final step must have answered: %s", stepSummary(steps))
	}
}

// Refusing a run fails that step only; the task still gets its answer.
func TestRefusedRunFailsTheStep(t *testing.T) {
	repo := newRepo(t)
	h, coder, _ := codingHarness(t, repo, store.Environment{Workdirs: []string{filepath.Dir(repo)}}, workOut("見送りました", "", ""))
	h.add("リポジトリにメモを足して")
	h.drainAll()
	if err := h.st.DecideStep(context.Background(), h.steps()[1].ID, false); err != nil {
		t.Fatal(err)
	}
	h.drainAll()
	steps := h.steps()
	if steps[1].State != store.StepFailed || steps[2].State != store.StepDone || len(coder.calls) != 0 {
		t.Fatalf("steps: %s", stepSummary(steps))
	}
	if out, _ := git(context.Background(), repo, "branch", "--list", "kanbo/*"); out != "" {
		t.Errorf("no branch should exist: %q", out)
	}
}

// An environment set to run without asking does so for the user's own requests, but a task that contains
// someone else's message still waits.
func TestAutoRunOnlyForOwnRequests(t *testing.T) {
	repo := newRepo(t)
	env := store.Environment{Workdirs: []string{filepath.Dir(repo)}, AutoRun: true, AllowShell: true}
	h, coder, _ := codingHarness(t, repo, env, workOut("足しました", "", ""))
	if _, _, err := h.st.AddEvent(context.Background(), "", store.ChannelManual, store.SenderSelf, "リポジトリにメモを足して", ""); err != nil {
		t.Fatal(err)
	}
	h.drainAll()
	if s := h.steps(); s[1].State != store.StepDone || len(coder.calls) != 1 || !coder.calls[0].AllowShell {
		t.Fatalf("own request must run at once: %s", stepSummary(s))
	}

	h2, coder2, _ := codingHarness(t, repo, env)
	h2.add("リポジトリにメモを足して")
	h2.drainAll()
	if s := h2.steps(); s[1].State != store.StepApproval || len(coder2.calls) != 0 {
		t.Fatalf("a request from someone else must wait: %s", stepSummary(s))
	}
}

// A repository outside the environment's folders is never run in: the task is answered in writing.
func TestRepoOutsideWorkdirsIsNotRun(t *testing.T) {
	repo := newRepo(t)
	h, coder, _ := codingHarness(t, repo, store.Environment{Workdirs: []string{filepath.Join(t.TempDir(), "elsewhere")}})
	h.add("リポジトリにメモを足して")
	h.drainAll()
	steps := h.steps()
	if len(steps) != 1 || steps[0].State != store.StepDone || len(coder.calls) != 0 {
		t.Fatalf("steps: %s", stepSummary(steps))
	}
	if _, why := h.eng.target(context.Background(), repo, steps[0].EnvID, ""); !strings.Contains(why, "作業してよいフォルダの外") {
		t.Errorf("why: %q", why)
	}
}

// The work branch is pushed only for repositories the environment lists.
func TestPushOnlyToListedRepos(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	remote := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := git(ctx, repo, "remote", "add", "origin", remote); err != nil {
		t.Fatal(err)
	}
	env := store.Environment{Workdirs: []string{filepath.Dir(repo)}, PushRepos: []string{repo}}
	h, _, _ := codingHarness(t, repo, env, workOut("足しました", "", ""))
	h.add("リポジトリにメモを足して")
	h.drainAll()
	if w, _ := h.st.ListWaitingSteps(ctx); len(w) != 1 || !w[0].WillPush {
		t.Fatalf("the approval must say that it pushes: %+v", w)
	}
	if err := h.st.DecideStep(ctx, h.steps()[1].ID, true); err != nil {
		t.Fatal(err)
	}
	h.drainAll()
	run := h.steps()[1]
	if got, err := git(ctx, remote, "show", run.Branch+":NOTES.md"); err != nil || got != "memo" || !strings.Contains(run.Result, "push しました") {
		t.Fatalf("pushed branch: %q %v, result: %s", got, err, run.Result)
	}
	if out, _ := git(ctx, remote, "branch", "--list"); strings.Contains(out, "main") || strings.Contains(out, "master") {
		t.Errorf("only the work branch may be pushed: %q", out)
	}
}

// With the environment set to run in herdr and herdr up, the agent is started there, in a folder that is
// the same for every step in the repository. With herdr down the step runs headless, and says so.
func TestCodingStepRunsInHerdr(t *testing.T) {
	repo := newRepo(t)
	h, coder, _ := codingHarness(t, repo, store.Environment{Workdirs: []string{filepath.Dir(repo)}, AutoRun: true, Herdr: true},
		workOut("メモを足しました", "", ""), nil, workOut("もう一度", "", ""), workOut("足しました", "", ""))
	h.eng.HerdrStatus = func(context.Context, string) (bool, bool, string) { return true, true, "herdr 0.9.5" }
	var notified []string
	h.eng.Notify = func(title, body string) { notified = append(notified, title+"｜"+body) }
	coder.during = func() { coder.calls[len(coder.calls)-1].Herdr.Blocked("確認で止まっています") }
	h.addSelf("リポジトリにメモを足して")
	h.drainAll()

	steps := h.steps()
	if len(steps) != 3 || steps[1].State != store.StepDone || steps[1].Landed != store.LandMerged {
		t.Fatalf("steps: %s", stepSummary(steps))
	}
	call := coder.calls[0]
	if call.Herdr == nil || call.Herdr.Label != "Kanbo: メモを足す" || !strings.HasPrefix(call.Dir, filepath.Join(h.eng.WorkRoot, "herdr", "repo-")) {
		t.Fatalf("call: herdr %+v, dir %q", call.Herdr, call.Dir)
	}
	if len(notified) != 1 || !strings.Contains(notified[0], "herdr で入力待ち") || !strings.Contains(notified[0], "メモを足す：確認で止まっています") {
		t.Errorf("the human must be told that the agent waits in herdr: %q", notified)
	}
	if _, err := os.Stat(call.Dir); !os.IsNotExist(err) {
		t.Errorf("the work folder must be gone after the run: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(repo, "NOTES.md")); err != nil || string(got) != "memo\n" {
		t.Errorf("file in the checkout: %q %v", got, err)
	}
}

// With herdr down the step runs headless, in a folder of its own, and its log says why.
func TestCodingStepRunsHeadlessWithoutHerdr(t *testing.T) {
	repo := newRepo(t)
	h, coder, _ := codingHarness(t, repo, store.Environment{Workdirs: []string{filepath.Dir(repo)}, AutoRun: true, Herdr: true}, workOut("メモを足しました", "", ""))
	h.eng.HerdrStatus = func(context.Context, string) (bool, bool, string) { return true, false, "herdr 0.9.5" }
	h.addSelf("リポジトリにメモを足して")
	h.drainAll()

	steps := h.steps()
	if len(steps) != 3 || steps[1].State != store.StepDone || len(coder.calls) != 1 {
		t.Fatalf("steps: %s", stepSummary(steps))
	}
	if call := coder.calls[0]; call.Herdr != nil || call.Dir != filepath.Join(h.eng.WorkRoot, steps[1].ID) {
		t.Errorf("call: herdr %+v, dir %q", call.Herdr, call.Dir)
	}
	lines, err := h.st.ListStepLog(context.Background(), steps[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range lines {
		found = found || strings.Contains(l.Text, "herdr が起動していないため")
	}
	if !found {
		t.Errorf("the log must say why the step ran headless: %+v", lines)
	}
}
