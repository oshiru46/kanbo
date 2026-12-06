package engine

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"kanbo/internal/store"
)

// landing sets up the user's own coding request in an environment that runs without asking, lets it run to
// its answer while during happens to the repository, and returns the step that ran.
func landing(t *testing.T, env store.Environment, fail bool, during func(repo string)) (*harness, string, store.Step) {
	t.Helper()
	repo := newRepo(t)
	env.Workdirs, env.AutoRun = []string{filepath.Dir(repo)}, true
	h, coder, _ := codingHarness(t, repo, env, workOut("終わりました", "", ""))
	coder.fail = fail
	if during != nil {
		coder.during = func() { during(repo) }
	}
	h.addSelf("リポジトリにメモを足して")
	h.drainAll()
	steps := h.steps()
	if len(steps) != 3 || steps[1].Branch == "" || steps[2].State != store.StepDone {
		t.Fatalf("steps: %s", stepSummary(steps))
	}
	return h, repo, steps[1]
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(context.Background(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func commitFile(t *testing.T, repo, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "-c", "commit.gpgsign=false", "commit", "-q", "--no-verify", "-m", name)
}

func openBranches(t *testing.T, h *harness) []store.OpenBranch {
	t.Helper()
	open, err := h.st.ListOpenBranches(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return open
}

// The user committed something else meanwhile: the work is merged, and both changes are there.
func TestLandingMergesWhenBothSidesMoved(t *testing.T) {
	h, repo, run := landing(t, store.Environment{}, false, func(repo string) { commitFile(t, repo, "OTHER.md", "mine\n") })
	for _, name := range []string{"NOTES.md", "OTHER.md"} {
		if _, err := os.Stat(filepath.Join(repo, name)); err != nil {
			t.Errorf("%s must be in the checkout: %v", name, err)
		}
	}
	if run.Landed != store.LandMerged || len(openBranches(t, h)) != 0 || mustGit(t, repo, "status", "--porcelain") != "" {
		t.Errorf("landed %q (%s)", run.Landed, run.LandNote)
	}
}

// The user moved to another branch meanwhile: the branch the work started from is moved forward without
// touching the files that are checked out.
func TestLandingIntoABranchThatIsNotCheckedOut(t *testing.T) {
	base := ""
	_, repo, run := landing(t, store.Environment{}, false, func(repo string) {
		base = mustGit(t, repo, "symbolic-ref", "--short", "HEAD")
		mustGit(t, repo, "checkout", "-q", "-b", "elsewhere")
	})
	if got := mustGit(t, repo, "show", base+":NOTES.md"); got != "memo" || run.Landed != store.LandMerged {
		t.Errorf("on %s: %q, landed %q (%s)", base, got, run.Landed, run.LandNote)
	}
	if _, err := os.Stat(filepath.Join(repo, "NOTES.md")); !os.IsNotExist(err) {
		t.Errorf("the checked-out branch must be left alone: %v", err)
	}
}

// A conflict leaves the repository as it was and the branch waiting for the human, who can throw it away.
func TestConflictLeavesTheBranchForTheHuman(t *testing.T) {
	ctx := context.Background()
	h, repo, run := landing(t, store.Environment{}, false, func(repo string) { commitFile(t, repo, "NOTES.md", "mine\n") })
	if got, _ := os.ReadFile(filepath.Join(repo, "NOTES.md")); string(got) != "mine\n" || mustGit(t, repo, "status", "--porcelain") != "" {
		t.Fatalf("the checkout must be as the user left it: %q", got)
	}
	open := openBranches(t, h)
	if run.Landed != "" || len(open) != 1 || !strings.Contains(open[0].Note, "衝突") || !strings.Contains(open[0].Note, "NOTES.md") {
		t.Fatalf("landed %q, open: %+v", run.Landed, open)
	}
	if in := h.llm.calls[len(h.llm.calls)-1].Input; !strings.Contains(in, "衝突") {
		t.Errorf("the answer must be told about the conflict: %s", in)
	}
	if err := h.eng.Land(ctx, run.TaskID); err == nil || !strings.Contains(err.Error(), "衝突") {
		t.Errorf("taking it in by hand must fail the same way: %v", err)
	}
	if err := h.eng.Discard(ctx, run.TaskID); err != nil {
		t.Fatal(err)
	}
	if out := mustGit(t, repo, "branch", "--list", "kanbo/*"); out != "" || len(openBranches(t, h)) != 0 || h.steps()[1].Landed != store.LandDiscarded {
		t.Errorf("the branch must be gone: %q", out)
	}
	if err := h.eng.Discard(ctx, run.TaskID); err == nil {
		t.Error("there is nothing left to discard")
	}
}

// A file the user has not committed is never overwritten: when it is where the work puts one, the merge is
// refused, nothing changes, and the note names the file. Once it is out of the way the work goes in.
func TestUncommittedChangesAreNotOverwritten(t *testing.T) {
	h, repo, run := landing(t, store.Environment{}, false, func(repo string) {
		if err := os.WriteFile(filepath.Join(repo, "NOTES.md"), []byte("draft\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	head := mustGit(t, repo, "rev-parse", "HEAD")
	if got, _ := os.ReadFile(filepath.Join(repo, "NOTES.md")); string(got) != "draft\n" || len(openBranches(t, h)) != 1 || run.Landed != "" ||
		!strings.Contains(run.LandNote, "未コミット") || !strings.Contains(run.LandNote, "NOTES.md") || !strings.Contains(run.LandNote, "何も変えていません") {
		t.Fatalf("file: %q, landed %q (%s)", got, run.Landed, run.LandNote)
	}
	if mustGit(t, repo, "status", "--porcelain") != "?? NOTES.md" {
		t.Errorf("the repository must be as it was: %s", mustGit(t, repo, "status", "--porcelain"))
	}
	os.Remove(filepath.Join(repo, "NOTES.md"))
	if err := h.eng.Land(context.Background(), run.TaskID); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "NOTES.md")); string(got) != "memo\n" || mustGit(t, repo, "rev-parse", "HEAD") == head || len(openBranches(t, h)) != 0 {
		t.Errorf("the work must be in: %q", got)
	}
}

// Work of a task with a failed step is not taken in by itself.
func TestFailedStepIsNotTakenIn(t *testing.T) {
	h, repo, run := landing(t, store.Environment{}, true, nil)
	open := openBranches(t, h)
	if _, err := os.Stat(filepath.Join(repo, "NOTES.md")); !os.IsNotExist(err) || run.Landed != "" || len(open) != 1 || !strings.Contains(open[0].Note, "うまくいかなかった") {
		t.Fatalf("stat: %v, landed %q, open: %+v", err, run.Landed, open)
	}
}

// An environment can be set to leave taking the work in to the human; a branch deleted by hand is noticed.
func TestManualMerge(t *testing.T) {
	ctx := context.Background()
	h, repo, run := landing(t, store.Environment{ManualMerge: true}, false, nil)
	open := openBranches(t, h)
	if _, err := os.Stat(filepath.Join(repo, "NOTES.md")); !os.IsNotExist(err) || len(open) != 1 || !strings.Contains(open[0].Note, "自動ではマージしない") {
		t.Fatalf("stat: %v, open: %+v", err, open)
	}
	mustGit(t, repo, "merge", "-q", run.Branch)
	mustGit(t, repo, "branch", "-D", run.Branch)
	if err := h.eng.Land(ctx, run.TaskID); err != nil {
		t.Fatal(err)
	}
	if got := h.steps()[1].Landed; got != store.LandGone || len(openBranches(t, h)) != 0 {
		t.Errorf("landed: %q", got)
	}
}

// After work was taken in, the environment's command for that repository runs there; its failure is told
// but does not undo the merge.
func TestCommandAfterMerge(t *testing.T) {
	var where string
	env := store.Environment{}
	h, repo, run := landingWith(t, &env, func(repo string) []store.MergeCommand {
		where = repo
		return []store.MergeCommand{{Repo: filepath.Join(repo, "..", "elsewhere"), Command: "exit 9"}, {Repo: filepath.Dir(repo), Command: "git tag deployed"}}
	})
	if got := mustGit(t, repo, "tag", "--list", "deployed"); got != "deployed" || run.Landed != store.LandMerged || !strings.Contains(run.LandNote, "を実行しました") {
		t.Fatalf("tag %q in %s, landed %q (%s)", got, where, run.Landed, run.LandNote)
	}
	if in := h.llm.calls[len(h.llm.calls)-1].Input; !strings.Contains(in, "git tag deployed") {
		t.Errorf("the answer must be told about the command: %s", in)
	}

	_, repo, run = landingWith(t, &store.Environment{}, func(repo string) []store.MergeCommand {
		return []store.MergeCommand{{Repo: repo, Command: "exit 9"}}
	})
	if _, err := os.Stat(filepath.Join(repo, "NOTES.md")); err != nil || run.Landed != store.LandMerged || !strings.Contains(run.LandNote, "失敗しました（終了コード 9）") {
		t.Fatalf("stat: %v, landed %q (%s)", err, run.Landed, run.LandNote)
	}
}

// landingWith is landing for an environment whose commands after a merge depend on where the repository is.
func landingWith(t *testing.T, env *store.Environment, commands func(repo string) []store.MergeCommand) (*harness, string, store.Step) {
	t.Helper()
	repo := newRepo(t)
	env.Workdirs, env.AutoRun, env.AfterMerge = []string{filepath.Dir(repo)}, true, commands(repo)
	h, _, _ := codingHarness(t, repo, *env, workOut("終わりました", "", ""))
	h.addSelf("リポジトリにメモを足して")
	h.drainAll()
	steps := h.steps()
	if len(steps) != 3 || steps[1].Branch == "" || steps[2].State != store.StepDone {
		t.Fatalf("steps: %s", stepSummary(steps))
	}
	return h, repo, steps[1]
}

// A check that fails before the merge keeps the work on its branch and says why; one that passes lets it in.
func TestCheckBeforeMerge(t *testing.T) {
	h2, repo2, run2 := landingBefore(t, &store.Environment{}, "exit 7")
	if run2.Landed != "" || !strings.Contains(run2.LandNote, "マージ前の検査に失敗") || !strings.Contains(run2.LandNote, "終了コード 7") {
		t.Fatalf("landed %q (%s)", run2.Landed, run2.LandNote)
	}
	if _, err := os.Stat(filepath.Join(repo2, "NOTES.md")); err == nil {
		t.Errorf("failed check must not take the work in")
	}
	// Work that failed its check is to be set right and done again, whatever the secretary said: the answer
	// is told so, and the task waits for "やり直す".
	if fin := parseStepIn(t, h2.llm.calls[len(h2.llm.calls)-1]); len(fin.StepResults) != 2 || fin.StepResults[1].State != store.StepFailed {
		t.Fatalf("step results given to the answer: %+v", fin.StepResults)
	}
	if task := h2.onlyTask(); task.State != store.TaskTodo || task.ActionKind != store.ActionRetry {
		t.Fatalf("task after a failed check: state %s kind %q", task.State, task.ActionKind)
	}

	_, repo3, run3 := landingBefore(t, &store.Environment{}, "exit 0")
	if _, err := os.Stat(filepath.Join(repo3, "NOTES.md")); err != nil || run3.Landed != store.LandMerged {
		t.Fatalf("stat: %v, landed %q (%s)", err, run3.Landed, run3.LandNote)
	}
}

func landingBefore(t *testing.T, env *store.Environment, command string) (*harness, string, store.Step) {
	t.Helper()
	repo := newRepo(t)
	env.Workdirs, env.AutoRun, env.BeforeMerge = []string{filepath.Dir(repo)}, true, []store.MergeCommand{{Repo: repo, Command: command}}
	h, _, _ := codingHarness(t, repo, *env, workOut("終わりました", "", ""))
	h.addSelf("リポジトリにメモを足して")
	h.drainAll()
	steps := h.steps()
	if len(steps) != 3 || steps[1].Branch == "" {
		t.Fatalf("steps: %s", stepSummary(steps))
	}
	return h, repo, steps[1]
}

// Taking back what was taken in: a revert commit, refused with the repository untouched when it cannot be done.
func TestRevertTakesBackTheWork(t *testing.T) {
	ctx := context.Background()
	h, repo, run := landing(t, store.Environment{}, false, nil)
	if run.Landed != store.LandMerged {
		t.Fatalf("landed %q", run.Landed)
	}
	if err := h.eng.Revert(ctx, run.TaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "NOTES.md")); !os.IsNotExist(err) || mustGit(t, repo, "status", "--porcelain") != "" {
		t.Errorf("the work must be undone and the tree clean: %v", err)
	}
	if h.steps()[1].Landed != store.LandReverted {
		t.Errorf("landed %q", h.steps()[1].Landed)
	}
	if err := h.eng.Revert(ctx, run.TaskID); err == nil {
		t.Error("it cannot be reverted twice")
	}
}

func TestRevertRefusesOnConflictAndLeavesTheRepoAlone(t *testing.T) {
	ctx := context.Background()
	h, repo, run := landing(t, store.Environment{}, false, nil)
	commitFile(t, repo, "NOTES.md", "later\n")
	head := mustGit(t, repo, "rev-parse", "HEAD")
	err := h.eng.Revert(ctx, run.TaskID)
	if err == nil || !strings.Contains(err.Error(), "衝突") {
		t.Fatalf("want a conflict: %v", err)
	}
	if mustGit(t, repo, "rev-parse", "HEAD") != head || mustGit(t, repo, "status", "--porcelain") != "" {
		t.Error("the repository must be as it was")
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "NOTES.md")); string(got) != "later\n" {
		t.Errorf("file: %q", got)
	}
}

func TestRevertRefusesWithUncommittedChanges(t *testing.T) {
	ctx := context.Background()
	h, repo, run := landing(t, store.Environment{}, false, nil)
	if err := os.WriteFile(filepath.Join(repo, "NOTES.md"), []byte("draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h.eng.Revert(ctx, run.TaskID); err == nil || !strings.Contains(err.Error(), "未コミット") {
		t.Fatalf("want a refusal: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "NOTES.md")); string(got) != "draft\n" {
		t.Errorf("file: %q", got)
	}
}

func TestRevertAMergeCommit(t *testing.T) {
	ctx := context.Background()
	h, repo, run := landing(t, store.Environment{}, false, func(repo string) { commitFile(t, repo, "OTHER.md", "mine\n") })
	if err := h.eng.Revert(ctx, run.TaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "NOTES.md")); !os.IsNotExist(err) {
		t.Errorf("NOTES.md must be gone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "OTHER.md")); err != nil {
		t.Errorf("the user's own change must stay: %v", err)
	}
}

// Uncommitted changes where the work changes something stop the merge, and then nothing at all is changed:
// not the branch, not the index, not a file. Changes elsewhere do not matter.
func TestUncommittedChangesInTheWayStopTheMerge(t *testing.T) {
	ctx := context.Background()
	const text = "one\ntwo\nthree\nfour\nfive\nsix\nseven\n"
	setup := func(local string) (repo, head string) {
		repo = newRepo(t)
		commitFile(t, repo, "a.txt", text)
		commitFile(t, repo, "b.txt", "b\n")
		base := mustGit(t, repo, "symbolic-ref", "--short", "HEAD")
		mustGit(t, repo, "checkout", "-q", "-b", "kanbo/work")
		commitFile(t, repo, "a.txt", strings.Replace(text, "one", "ONE", 1))
		commitFile(t, repo, "b.txt", "B\n")
		if err := os.Mkdir(filepath.Join(repo, "dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, "dir/new.txt", "new\n")
		mustGit(t, repo, "checkout", "-q", base)
		mustGit(t, repo, "config", "branch.kanbo/work."+baseKey, base)
		if local != "" {
			if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte(local), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return repo, mustGit(t, repo, "rev-parse", "HEAD")
	}
	read := func(repo, name string) string {
		got, err := os.ReadFile(filepath.Join(repo, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}

	// Nothing uncommitted: everything is updated.
	repo, head := setup("")
	if _, from, to, err := merge(ctx, host{}, repo, "kanbo/work", false); err != nil || from != head || to == head {
		t.Fatalf("merge: %v (%s..%s)", err, from, to)
	}
	if read(repo, "a.txt") != strings.Replace(text, "one", "ONE", 1) || read(repo, "b.txt") != "B\n" || mustGit(t, repo, "status", "--porcelain") != "" || hasBranch(ctx, host{}, repo, "kanbo/work") {
		t.Errorf("status %q", mustGit(t, repo, "status", "--porcelain"))
	}

	// Uncommitted changes to a file the work changed, in another part of it or in the same lines: refused.
	for _, local := range []string{strings.Replace(text, "seven", "SEVEN", 1), strings.Replace(text, "one", "uno", 1)} {
		repo, head = setup(local)
		_, _, _, err := merge(ctx, host{}, repo, "kanbo/work", false)
		if err == nil || !strings.Contains(err.Error(), "a.txt") || !strings.Contains(err.Error(), "何も変えていません") {
			t.Fatalf("merge: %v", err)
		}
		if read(repo, "a.txt") != local || read(repo, "b.txt") != "b\n" || mustGit(t, repo, "rev-parse", "HEAD") != head ||
			mustGit(t, repo, "status", "--porcelain") != "M a.txt" || !hasBranch(ctx, host{}, repo, "kanbo/work") {
			t.Errorf("the repository must be as it was: %q", mustGit(t, repo, "status", "--porcelain"))
		}
	}

	// An untracked file where the work needs a folder: refused, and the file is still there.
	repo, head = setup("")
	if err := os.WriteFile(filepath.Join(repo, "dir"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := merge(ctx, host{}, repo, "kanbo/work", false); err == nil || !strings.Contains(err.Error(), "何も変えていません") {
		t.Fatalf("merge: %v", err)
	}
	if read(repo, "dir") != "mine\n" || read(repo, "b.txt") != "b\n" || mustGit(t, repo, "rev-parse", "HEAD") != head || !hasBranch(ctx, host{}, repo, "kanbo/work") {
		t.Errorf("the repository must be as it was: %q", mustGit(t, repo, "status", "--porcelain"))
	}

	// Uncommitted changes to a file the work did not change do not matter.
	repo, _ = setup("")
	if err := os.WriteFile(filepath.Join(repo, "c.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := merge(ctx, host{}, repo, "kanbo/work", false); err != nil || read(repo, "b.txt") != "B\n" || read(repo, "c.txt") != "mine\n" {
		t.Fatalf("merge: %v", err)
	}

	// Both sides committed changes to the same lines: a conflict, nothing changed.
	repo, head = setup("")
	commitFile(t, repo, "a.txt", strings.Replace(text, "one", "uno", 1))
	head = mustGit(t, repo, "rev-parse", "HEAD")
	_, _, _, err := merge(ctx, host{}, repo, "kanbo/work", false)
	if err == nil || !strings.Contains(err.Error(), "衝突") || !strings.Contains(err.Error(), "a.txt") {
		t.Fatalf("merge: %v", err)
	}
	if mustGit(t, repo, "rev-parse", "HEAD") != head || mustGit(t, repo, "status", "--porcelain") != "" || !hasBranch(ctx, host{}, repo, "kanbo/work") {
		t.Errorf("the repository must be as it was")
	}
}

// The note that tells the human to use the buttons is given only for a branch the screen lists, and it
// says where the buttons are; a settled branch gets no such note.
func TestOpenBranchHintMatchesList(t *testing.T) {
	ctx := context.Background()
	h, _, run := landing(t, store.Environment{ManualMerge: true}, false, nil)
	if len(openBranches(t, h)) != 1 {
		t.Fatal("the branch must be listed")
	}
	text, checkFail, err := h.eng.landFinished(ctx, run.TaskID, h.steps())
	if err != nil || !strings.Contains(text, "マージ待ちの変更") || checkFail {
		t.Fatalf("open branch: %q, %v (check failed: %v)", text, err, checkFail)
	}
	if err := h.eng.Discard(ctx, run.TaskID); err != nil {
		t.Fatal(err)
	}
	text, _, err = h.eng.landFinished(ctx, run.TaskID, h.steps())
	if err != nil || strings.Contains(text, "マージ待ちの変更") || len(openBranches(t, h)) != 0 {
		t.Errorf("settled branch: %q, %v", text, err)
	}
}

// Work that is not finished cannot be taken in, by whatever button: while the task still has a step to run,
// its branch holds half of the change. It is not listed as waiting either. Once the steps are over it is.
func TestUnfinishedWorkIsNotTakenIn(t *testing.T) {
	ctx := context.Background()
	h, repo, run := landing(t, store.Environment{ManualMerge: true}, false, nil)
	if len(openBranches(t, h)) != 1 {
		t.Fatalf("finished work that was held back must be listed: %s", run.LandNote)
	}
	// A new round of the task begins: its first step is running.
	sources, err := h.st.RoundSources(ctx, run.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.RestartTask(ctx, run.TaskID, "もう一度"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.BeginRound(ctx, run.TaskID, sources); err != nil {
		t.Fatal(err)
	}
	head := mustGit(t, repo, "rev-parse", "HEAD")
	if err := h.eng.Land(ctx, run.TaskID); err == nil || !strings.Contains(err.Error(), "作業の途中") {
		t.Fatalf("land: %v", err)
	}
	if mustGit(t, repo, "rev-parse", "HEAD") != head || !hasBranch(ctx, host{}, repo, run.Branch) || len(openBranches(t, h)) != 0 {
		t.Errorf("nothing may be merged, and the branch is not listed as waiting")
	}
}

// The check sees what the merge would make, not the work alone: a pass is for the work together with the
// target branch as it was, and when the target has moved since, the merge button checks again.
func TestCheckSeesTheMergeResult(t *testing.T) {
	ctx := context.Background()
	command := "test ! -f later.txt"
	if runtime.GOOS == "windows" {
		command = "if (Test-Path later.txt) { exit 7 }"
	}
	h, repo, run := landingBefore(t, &store.Environment{ManualMerge: true}, command)
	if run.Landed != "" || !strings.Contains(run.LandNote, "検査は済んでいます") {
		t.Fatalf("the work alone passes and waits: %q (%s)", run.Landed, run.LandNote)
	}
	// The target moves on, to something the work does not go with.
	commitFile(t, repo, "later.txt", "x\n")
	head := mustGit(t, repo, "rev-parse", "HEAD")
	if err := h.eng.Land(ctx, run.TaskID); err == nil || !strings.Contains(err.Error(), "マージ前の検査に失敗") {
		t.Fatalf("land: %v", err)
	}
	if mustGit(t, repo, "rev-parse", "HEAD") != head {
		t.Errorf("work that fails together with the target must not go in")
	}
}
