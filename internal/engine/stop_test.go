package engine

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"kanbo/internal/store"
)

// stoppedRun runs a coding step whose agent writes a file and then hangs until the human stops it.
func stoppedRun(t *testing.T, discard bool) (*harness, store.Step, string) {
	t.Helper()
	repo := newRepo(t)
	h, coder, _ := codingHarness(t, repo, store.Environment{Workdirs: []string{filepath.Dir(repo)}}, workOut("止められました", "", ""))
	coder.hang = map[int]bool{0: true}
	coder.during = func() {
		for _, st := range h.steps() {
			if st.State == store.StepRunning && st.Category == store.CategoryCoding {
				// Asking twice is safe.
				for range 2 {
					if err := h.eng.StopStep(context.Background(), st.ID, discard); err != nil {
						t.Errorf("stop: %v", err)
					}
				}
			}
		}
	}
	h.add("リポジトリにメモを足して")
	h.drainAll()
	if err := h.st.DecideStep(context.Background(), h.steps()[1].ID, true); err != nil {
		t.Fatal(err)
	}
	h.drainAll()
	return h, h.steps()[1], repo
}

func TestStopKeepsChangesOnTheBranch(t *testing.T) {
	h, run, repo := stoppedRun(t, false)
	if run.State != store.StepFailed || !strings.Contains(run.Error, "ユーザーが止めました") {
		t.Fatalf("step: %s %q", stepSummary(h.steps()), run.Error)
	}
	if run.Branch != "kanbo/"+run.TaskID || !strings.Contains(run.Diff, "NOTES.md") {
		t.Errorf("the changes must stay on the branch: %+v", run)
	}
	if out, _ := git(context.Background(), repo, "branch", "--list", "kanbo/*"); out == "" {
		t.Error("the work branch must be kept")
	}
	if err := h.eng.StopStep(context.Background(), run.ID, false); !errors.Is(err, ErrNotRunning) {
		t.Errorf("stopping a finished step: %v", err)
	}
}

func TestStopCanDiscardChanges(t *testing.T) {
	h, run, repo := stoppedRun(t, true)
	if run.State != store.StepFailed || !strings.Contains(run.Error, "捨てました") || run.Branch != "" {
		t.Fatalf("step: %s %+v", stepSummary(h.steps()), run)
	}
	if out, _ := git(context.Background(), repo, "branch", "--list", "kanbo/*"); out != "" {
		t.Errorf("no branch must be left: %q", out)
	}
}

// Discarding goes back to where the step began: below what the step itself committed when it ran out of time
// and was started again, and not below the work of the step before it.
func TestStepBeganIsBelowItsOwnPartialCommits(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	commit := func(name, message string) string {
		commitFile(t, repo, name, name+"\n")
		mustGit(t, repo, "commit", "--amend", "--no-verify", "-m", message)
		return mustGit(t, repo, "rev-parse", "HEAD")
	}
	earlier := commit("a.txt", "前のステップ\n\nKanbo step step_a")
	commit("b1.txt", "次のステップ（途中）\n\nKanbo step step_b")
	head := commit("b2.txt", "次のステップ（途中）\n\nKanbo step step_b")
	if began, left := stepBegan(ctx, host{}, repo, head, "step_b"); began != earlier || left {
		t.Errorf("began at %s (left %v), want %s", began, left, earlier)
	}
	// A step that committed nothing yet began at the head.
	if began, left := stepBegan(ctx, host{}, repo, head, "step_c"); began != head || left {
		t.Errorf("a step without commits: %s %v", began, left)
	}
	// Its older commit under someone else's is not dropped, and is reported.
	other := commit("c.txt", "別の作業\n\nKanbo step step_c")
	head = commit("b3.txt", "次のステップ（途中）\n\nKanbo step step_b")
	if began, left := stepBegan(ctx, host{}, repo, head, "step_b"); began != other || !left {
		t.Errorf("under another step's commit: %s %v, want %s true", began, left, other)
	}
}
