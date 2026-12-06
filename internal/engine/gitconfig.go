package engine

import (
	"context"
	"strconv"
	"strings"

	"kanbo/internal/store"
)

// The git settings of Kanbo's own for a repository of a project (see store/gitconfig.go), as git sees them:
// for the screen where they are entered, so that the human can tell what Kanbo's commits will really use.

// shownGitKeys are always shown, set or not: they decide how a commit is signed.
var shownGitKeys = []string{"commit.gpgsign", "gpg.format", "user.signingkey", "gpg.program", "gpg.ssh.program"}

// minGitConfigEnv is the first git that reads GIT_CONFIG_COUNT (2.31).
var minGitConfigEnv = [2]int{2, 31}

// gitVersionAtLeast reads what git --version printed ("git version 2.45.1.windows.1") and compares it.
func gitVersionAtLeast(out string, want [2]int) (known, ok bool) {
	f := strings.Fields(out)
	if len(f) < 3 {
		return false, false
	}
	parts := strings.SplitN(f[2], ".", 3)
	if len(parts) < 2 {
		return false, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false, false
	}
	return true, major > want[0] || major == want[0] && minor >= want[1]
}

// RepoGitConfig says what git takes the signing keys (and each of Kanbo's own keys) to be in the repository,
// with Kanbo's settings on top, the way Kanbo runs git there. What keeps git from being asked is said in the
// answer's Note, with Available false; it is never an error.
func (e *Engine) RepoGitConfig(ctx context.Context, repo store.Repo) store.GitConfigView {
	out := store.GitConfigView{RepoID: repo.ID, Settings: repo.GitConfig, Values: []store.GitValue{}, Notes: []string{}}
	if out.Settings == nil {
		out.Settings = []store.GitSetting{}
	}
	env, ok, why := e.repoEnv(ctx, repo)
	if !ok {
		out.Note = why
		return out
	}
	out.Environment = env.Name
	ctx, cancel := context.WithTimeout(ctx, worktreesTimeout)
	defer cancel()
	h := e.hostOf(env).withGitConfig(repo.GitConfig)
	if !h.local() && !strings.HasPrefix(repo.Path, "/") {
		out.Note = "実行環境「" + env.Name + "」のリポジトリは / から始まるパスで書いてください"
		return out
	}
	version, err := h.output(ctx, "git", "--version")
	if err != nil {
		out.Note = "実行環境「" + env.Name + "」で git を実行できませんでした"
		if ctx.Err() != nil {
			out.Note = "実行環境「" + env.Name + "」から時間内に答えがありませんでした"
		}
		return out
	}
	out.GitVersion = strings.TrimPrefix(version, "git version ")
	if known, recent := gitVersionAtLeast(version, minGitConfigEnv); known && !recent && len(repo.GitConfig) > 0 {
		out.Notes = append(out.Notes, "この git（"+out.GitVersion+"）は 2.31 より古いため、Kanbo の git 設定を読みません。設定は効いていません。git を新しくしてください")
	}
	if _, err := h.git(ctx, repo.Path, "rev-parse", "--show-toplevel"); err != nil {
		out.Note = "git のリポジトリとして開けませんでした（" + err.Error() + "）"
		return out
	}
	mine := map[string]bool{}
	keys := []string{}
	for _, s := range repo.GitConfig {
		mine[strings.ToLower(s.Key)] = true
		keys = append(keys, s.Key)
	}
	for _, k := range shownGitKeys {
		if !mine[k] {
			keys = append(keys, k)
		}
	}
	for _, k := range keys {
		v := store.GitValue{Key: k}
		// --show-origin prints "<origin>\t<value>"; nothing (exit 1) when the key has no value.
		if line, err := h.git(ctx, repo.Path, "config", "--show-origin", "--get", k); err == nil {
			v.Set = true
			v.Origin, v.Value, _ = strings.Cut(line, "\t")
			v.Kanbo = mine[strings.ToLower(k)] && v.Origin == "command line:"
		}
		out.Values = append(out.Values, v)
	}
	out.Available = true
	if h.local() {
		if id, _ := e.Store.GetSetting(ctx, store.SettingCommitSigning); id != "" {
			out.Notes = append(out.Notes, "Kanbo の署名鍵（保管庫）が選ばれているため、このPCで Kanbo がするコミットはその鍵で署名されます。ここでの gpg.* ・ user.signingkey ・ commit.gpgsign より、そちらが優先します（エージェントが自分でする git には、ここでの設定が効きます）")
		}
	}
	return out
}
