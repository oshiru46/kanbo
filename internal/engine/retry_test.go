package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kanbo/internal/store"
)

// lockSigning makes every commit in repo (and its worktrees) fail the way a locked 1Password does: signing
// is asked for and the signing program does not answer. unlock undoes it.
func lockSigning(t *testing.T, repo string) (unlock func()) {
	t.Helper()
	missing := filepath.Join(t.TempDir(), "no-such-signer")
	for _, args := range [][]string{{"config", "commit.gpgsign", "true"}, {"config", "gpg.program", missing}} {
		mustGit(t, repo, args...)
	}
	return func() { mustGit(t, repo, "config", "commit.gpgsign", "false") }
}

// A commit that fails (signing timed out in 1Password) fails the step, and the task waits for "やり直す",
// whatever the secretary answered: here it says there is nothing left to do and drafts a reply.
func TestCommitFailureOffersRetry(t *testing.T) {
	repo := newRepo(t)
	lockSigning(t, repo)
	answer := workOut("コミットできませんでした", "コミットに失敗しました。", "")
	answer["action_kind"], answer["summary"] = "ack", "終わりました"
	h, _, _ := codingHarness(t, repo, store.Environment{Workdirs: []string{filepath.Dir(repo)}, AutoRun: true}, answer)
	h.addSelf("リポジトリにメモを足して")
	h.drainAll()

	steps := h.steps()
	if len(steps) != 3 || steps[1].State != store.StepFailed || !strings.Contains(steps[1].Error, "コミットできませんでした") {
		t.Fatalf("the run must fail at its commit: %s (%s)", stepSummary(steps), steps[1].Error)
	}
	task := h.onlyTask()
	if task.State != store.TaskTodo || task.ActionKind != store.ActionRetry || task.Draft != "" || !task.UserAction {
		t.Fatalf("the task must wait for やり直す: state %s kind %q draft %q", task.State, task.ActionKind, task.Draft)
	}
}

// The folder a failed commit left behind holds the work branch. Once signing works again, doing the work
// again commits what is in it and removes it, so the branch is free; while signing still fails, it says so.
func TestReclaimKeptWorktree(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	root := filepath.Join(t.TempDir(), "worktrees")
	kept, next := filepath.Join(root, "step_old"), filepath.Join(root, "step_new")
	branch := "kanbo/task_x"
	mustGit(t, repo, "worktree", "add", "-b", branch, kept, "HEAD")
	if err := os.WriteFile(filepath.Join(kept, "NOTES.md"), []byte("memo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	unlock := lockSigning(t, repo)

	if why := reclaimKept(ctx, host{}, repo, branch, next); !strings.Contains(why, "もう一度コミットしようとしましたが失敗") {
		t.Fatalf("still locked: %q", why)
	}
	if _, err := os.Stat(filepath.Join(kept, "NOTES.md")); err != nil {
		t.Fatalf("the changes must stay where they are: %v", err)
	}

	unlock()
	if why := reclaimKept(ctx, host{}, repo, branch, next); why != "" {
		t.Fatalf("unlocked: %q", why)
	}
	if _, err := os.Stat(kept); !os.IsNotExist(err) || inUse(ctx, host{}, repo, branch) {
		t.Fatalf("the folder must be gone and the branch free: %v", err)
	}
	if got := mustGit(t, repo, "show", branch+":NOTES.md"); got != "memo" {
		t.Fatalf("the changes must be committed on the branch: %q", got)
	}
	// A worktree that is not Kanbo's is not touched.
	own := filepath.Join(t.TempDir(), "mine")
	mustGit(t, repo, "worktree", "add", own, branch)
	if why := reclaimKept(ctx, host{}, repo, branch, next); why != "" || !inUse(ctx, host{}, repo, branch) {
		t.Fatalf("someone else's worktree: %q", why)
	}
}
