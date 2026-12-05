package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kanbo/internal/store"
)

// With a home for the branch, the work starts from that branch, is merged in Kanbo's own worktree, and the
// command after the merge runs there. The human's folder, on a branch of their own and with an uncommitted
// file exactly where the work puts one, is not touched at all. The merge can be taken back there as well.
func TestHomeKeepsTheHumansFolderOutOfIt(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	base := mustGit(t, repo, "symbolic-ref", "--short", "HEAD")
	mustGit(t, repo, "checkout", "-q", "-b", "mine")
	commitFile(t, repo, "MINE.md", "only on my branch\n")
	if err := os.WriteFile(filepath.Join(repo, "NOTES.md"), []byte("draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mine := mustGit(t, repo, "rev-parse", "HEAD")

	env := store.Environment{Workdirs: []string{filepath.Dir(repo)}, AutoRun: true, AllowShell: true,
		HomeBranches: []store.HomeBranch{{Repo: repo, Branch: base}},
		AfterMerge:   []store.MergeCommand{{Repo: repo, Command: "git rev-parse HEAD > ran.txt"}}}
	h, _, _ := codingHarness(t, repo, env, workOut("終わりました", "", ""))
	h.addSelf("リポジトリにメモを足して")
	h.drainAll()
	steps := h.steps()
	if len(steps) != 3 || steps[1].Landed != store.LandMerged || !strings.Contains(steps[1].LandNote, base+" にマージしました") {
		t.Fatalf("steps: %s (%s)", stepSummary(steps), steps[1].LandNote)
	}

	home := checkedOutAt(ctx, host{}, repo, base)
	if home == "" || (host{}).sameDir(home, repo) {
		t.Fatalf("home: %q", home)
	}
	if got, _ := os.ReadFile(filepath.Join(home, "NOTES.md")); string(got) != "memo\n" {
		t.Errorf("the work must be in the home: %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, "MINE.md")); err == nil {
		t.Error("the work must start from the home branch, not from what the folder has open")
	}
	if _, err := os.Stat(filepath.Join(home, "ran.txt")); err != nil {
		t.Errorf("the command after the merge must run in the home: %v (%s)", err, steps[1].LandNote)
	}
	// The human's folder: same branch, same commit, the uncommitted file as it was.
	if got, _ := os.ReadFile(filepath.Join(repo, "NOTES.md")); string(got) != "draft\n" {
		t.Errorf("the human's file: %q", got)
	}
	if mustGit(t, repo, "symbolic-ref", "--short", "HEAD") != "mine" || mustGit(t, repo, "rev-parse", "HEAD") != mine || mustGit(t, repo, "status", "--porcelain") != "?? NOTES.md" {
		t.Errorf("the human's folder changed: %s", mustGit(t, repo, "status", "--porcelain", "-b"))
	}

	os.Remove(filepath.Join(home, "ran.txt"))
	if err := h.eng.Revert(ctx, steps[1].TaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "NOTES.md")); !os.IsNotExist(err) {
		t.Errorf("the revert must undo the work in the home: %v", err)
	}
}

// The branch cannot have its home elsewhere while the human's folder has it open: the step says so.
func TestHomeNeedsTheFolderOnAnotherBranch(t *testing.T) {
	repo := newRepo(t)
	base := mustGit(t, repo, "symbolic-ref", "--short", "HEAD")
	if _, err := ensureHome(context.Background(), host{}, t.TempDir(), repo, base); err == nil || !strings.Contains(err.Error(), "別のブランチに切り替えて") {
		t.Fatalf("err: %v", err)
	}
	if _, err := ensureHome(context.Background(), host{}, t.TempDir(), repo, "nope"); err == nil {
		t.Fatal("a branch that does not exist has no home")
	}
}
