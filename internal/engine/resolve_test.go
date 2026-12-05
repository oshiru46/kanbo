package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kanbo/internal/store"
)

// conflicting leaves a task whose work (NOTES.md: "memo") conflicts with what the user committed meanwhile
// (NOTES.md: "mine"), so that it was not taken in.
func conflicting(t *testing.T, manual bool) (*harness, *fakeCoder, string, store.Step) {
	t.Helper()
	repo := newRepo(t)
	env := store.Environment{Workdirs: []string{filepath.Dir(repo)}, AutoRun: true, ManualMerge: manual}
	h, coder, _ := codingHarness(t, repo, env, workOut("終わりました", "", ""), workOut("衝突を解消して取り込みました", "", ""))
	coder.during = func() { commitFile(t, repo, "NOTES.md", "mine\n") }
	h.addSelf("リポジトリにメモを足して")
	h.drainAll()
	coder.during = nil
	if manual {
		// Nothing was tried yet: the human asks, and is told about the conflict.
		if err := h.eng.Land(context.Background(), h.onlyTask().ID); err == nil {
			t.Fatal("the work conflicts")
		}
	}
	steps := h.steps()
	if open := openBranches(t, h); len(steps) != 3 || len(open) != 1 || !strings.Contains(open[0].Note, "衝突") {
		t.Fatalf("steps: %s, open: %+v", stepSummary(steps), open)
	}
	return h, coder, repo, steps[1]
}

// Asked to, Kanbo merges the branch the work goes into into the work branch, lets the agent settle the
// conflict, commits the merge and takes the work in.
func TestResolveSettlesTheConflictAndTakesTheWorkIn(t *testing.T) {
	for _, manual := range []bool{false, true} {
		resolveAndTakeIn(t, manual)
	}
}

func resolveAndTakeIn(t *testing.T, manual bool) {
	ctx := context.Background()
	h, coder, repo, run := conflicting(t, manual)
	coder.files = map[string]string{"NOTES.md": "mine\nmemo\n"}
	calls := len(coder.calls)
	if err := h.eng.Resolve(ctx, run.TaskID); err != nil {
		t.Fatal(err)
	}
	h.drainAll()

	steps := h.steps()
	if len(steps) != 3 || steps[1].Action != store.ActionResolve || steps[1].State != store.StepDone || steps[2].State != store.StepDone || steps[1].Landed != store.LandMerged {
		t.Fatalf("steps: %s (%s / %s)", stepSummary(steps), steps[1].Error, steps[1].LandNote)
	}
	if len(coder.calls) != calls+1 {
		t.Fatalf("agent calls: %d", len(coder.calls)-calls)
	}
	in := coder.calls[calls].Input
	for _, want := range []string{`"merge_conflict":{"into":"`, `"files":["NOTES.md"]`, `"may_ask":false`, `"may_request_commands":false`} {
		if !strings.Contains(in, want) {
			t.Errorf("the agent must be told %s: %s", want, in)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "NOTES.md")); string(got) != "mine\nmemo\n" {
		t.Errorf("file: %q", got)
	}
	if mustGit(t, repo, "status", "--porcelain") != "" || mustGit(t, repo, "branch", "--list", "kanbo/*") != "" || len(openBranches(t, h)) != 0 {
		t.Errorf("the tree must be clean and the branch gone: %q", mustGit(t, repo, "status", "--porcelain"))
	}
	if merges := mustGit(t, repo, "log", "--merges", "--format=%s"); !strings.Contains(merges, "衝突を解消") {
		t.Errorf("the merge must be a commit of its own: %q", merges)
	}
	if h.onlyTask().State != store.TaskAwaitingApproval {
		t.Errorf("task: %s", h.onlyTask().State)
	}
}

// A conflict that was not settled (markers left, or the agent gave up) is not committed: the work branch
// stays as it was, still waiting, and the repository is not touched.
func TestResolveGivesUpWithoutLeavingHalfAMerge(t *testing.T) {
	ctx := context.Background()
	for name, spoil := range map[string]func(*fakeCoder){
		"衝突の印": func(c *fakeCoder) {
			c.files = map[string]string{"NOTES.md": "<<<<<<< HEAD\nmemo\n=======\nmine\n>>>>>>> main\n"}
		},
		"決められません": func(c *fakeCoder) { c.fail = true },
	} {
		h, coder, repo, run := conflicting(t, false)
		tip := mustGit(t, repo, "rev-parse", "refs/heads/"+run.Branch)
		head := mustGit(t, repo, "rev-parse", "HEAD")
		spoil(coder)
		if err := h.eng.Resolve(ctx, run.TaskID); err != nil {
			t.Fatal(err)
		}
		h.drainAll()
		steps := h.steps()
		if len(steps) != 3 || steps[1].State != store.StepFailed || !strings.Contains(steps[1].Error, "合流は取り消しました") {
			t.Fatalf("%s: steps: %s (%s)", name, stepSummary(steps), steps[1].Error)
		}
		if name == "衝突の印" && !strings.Contains(steps[1].Error, name) {
			t.Errorf("error: %s", steps[1].Error)
		}
		if mustGit(t, repo, "rev-parse", "refs/heads/"+run.Branch) != tip || mustGit(t, repo, "rev-parse", "HEAD") != head || mustGit(t, repo, "status", "--porcelain") != "" {
			t.Errorf("%s: the branch and the checkout must be as they were", name)
		}
		if got, _ := os.ReadFile(filepath.Join(repo, "NOTES.md")); string(got) != "mine\n" || len(openBranches(t, h)) != 1 {
			t.Errorf("%s: file %q, open %+v", name, got, openBranches(t, h))
		}
	}
}

// Nothing to settle: no branch is waiting.
func TestResolveNeedsAWaitingBranch(t *testing.T) {
	h, _, run := landing(t, store.Environment{}, false, nil)
	if err := h.eng.Resolve(context.Background(), run.TaskID); err == nil {
		t.Error("work that was taken in has nothing to resolve")
	}
}
