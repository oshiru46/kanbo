package engine

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"

	"kanbo/internal/store"
)

// A home of Kanbo's own for the branch work goes into. Merging into the folder the human works in means
// changing files under their hands: whatever is uncommitted there is in the way, or at risk. An environment
// can instead name, per repository, a branch that Kanbo keeps checked out in a worktree of its own. Work on
// that repository then starts from that branch and is merged there, with plain git and nobody else's files
// around; the commands before and after a merge run there too. The human's folder stays on a branch of
// their own and is never touched: they bring the work over with git when they want it.

// homeBranch is the branch the environment keeps a home for in this repository, or "".
func homeBranch(ctx context.Context, h host, env store.Environment, root string) string {
	for _, b := range env.HomeBranches {
		if h.under(ctx, root, []string{b.Repo}) {
			return b.Branch
		}
	}
	return ""
}

func (h host) sameDir(a, b string) bool {
	if h.local() {
		return strings.EqualFold(realPath(a), realPath(b))
	}
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

// realPath is a folder of this machine under the name it really has. The same folder can be written in
// more than one way (through a link, or with a short name such as RUNNER~1 on Windows), and git prints
// the real one: paths are compared in that form.
func realPath(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return filepath.Clean(p)
}

// checkedOutAt is the folder of the worktree (the repository's own folder included) that has the branch
// checked out, or "" when none has.
func checkedOutAt(ctx context.Context, h host, root, branch string) string {
	list, _ := h.git(ctx, root, "worktree", "list", "--porcelain")
	dir := ""
	for _, line := range strings.Split(list, "\n") {
		line = strings.TrimSpace(line)
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			dir = h.clean(p)
		} else if line == "branch refs/heads/"+branch {
			return dir
		}
	}
	return ""
}

// ensureHome makes sure the branch is checked out in a worktree that is not the human's folder, and
// returns where. One that is already there is used as it is.
func ensureHome(ctx context.Context, h host, localRoot, root, branch string) (string, error) {
	if !hasBranch(ctx, h, root, branch) {
		return "", errors.New("マージ先に決めてあるブランチ " + branch + " が、リポジトリにありません")
	}
	h.git(ctx, root, "worktree", "prune")
	if at := checkedOutAt(ctx, h, root, branch); at != "" {
		if h.sameDir(at, root) {
			return "", errors.New("リポジトリのフォルダ（" + root + "）が " + branch + " を開いています。この実行環境は " + branch +
				" を Kanbo 専用の作業場所に置く設定なので、フォルダは別のブランチに切り替えてください（例：git switch -c work）")
		}
		return at, nil
	}
	sum := sha1.Sum([]byte(strings.ToLower(root) + "\n" + branch))
	dir, err := h.workDir(ctx, localRoot, "home-"+hex.EncodeToString(sum[:6]))
	if err != nil {
		return "", err
	}
	h.removeAll(ctx, dir) // no worktree is registered there any more
	if out, err := h.gitAll(ctx, root, "worktree", "add", dir, branch); err != nil {
		return "", errors.New(branch + " を置く作業場所を用意できませんでした（" + lastLines(out, 1) + "）")
	}
	return dir, nil
}
