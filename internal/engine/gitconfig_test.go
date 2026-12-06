package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"kanbo/internal/store"
)

// No settings of Kanbo's own: nothing is added to what git is started with, so it runs exactly as before.
func TestNoGitConfigAddsNothing(t *testing.T) {
	h := host{}.withGitConfig(nil)
	if h.gitConfig != "" || h.gitEnv() != nil {
		t.Fatalf("an empty list left %q", h.gitConfig)
	}
	for _, kv := range h.command(context.Background(), "", nil, "git", "--version").Env {
		if strings.HasPrefix(kv, "GIT_CONFIG_COUNT=") && !slices.Contains(os.Environ(), kv) {
			t.Errorf("a variable was added: %s", kv)
		}
	}
	if (host{}.withGitConfig([]store.GitSetting{})) != (host{}) {
		t.Error("an empty list changed the host")
	}
}

// The settings are on top of the repository's: listed keys win over its local configuration, the others
// stay as the repository has them, and nothing is written into its configuration.
func TestGitConfigOnTop(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	mustGit(t, repo, "config", "gpg.format", "openpgp")
	mustGit(t, repo, "config", "kanbo-test.kept", "mine")
	h := host{}.withGitConfig([]store.GitSetting{{Key: "gpg.format", Value: "ssh"}, {Key: "gpg.ssh.program", Value: "C:/x y/kanbo.exe"}})
	if got, _ := h.git(ctx, repo, "config", "--get", "gpg.format"); got != "ssh" {
		t.Errorf("gpg.format with Kanbo's settings: %q", got)
	}
	if got, _ := h.git(ctx, repo, "config", "--get", "gpg.ssh.program"); got != "C:/x y/kanbo.exe" {
		t.Errorf("gpg.ssh.program with Kanbo's settings: %q", got)
	}
	if got, _ := h.git(ctx, repo, "config", "--get", "kanbo-test.kept"); got != "mine" {
		t.Errorf("a key Kanbo does not set: %q", got)
	}
	if got, _ := git(ctx, repo, "config", "--get", "gpg.format"); got != "openpgp" {
		t.Errorf("the repository's own configuration was changed: %q", got)
	}
	if got, _ := git(ctx, repo, "config", "--get", "gpg.ssh.program"); got != "" {
		t.Errorf("a setting was written into the repository: %q", got)
	}
	// What says the commit is to be signed reaches the commit: a program that does not exist makes it fail.
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a"), 0o644)
	mustGit(t, repo, "add", "-A")
	bad := host{}.withGitConfig([]store.GitSetting{{Key: "commit.gpgsign", Value: "true"}, {Key: "gpg.format", Value: "openpgp"}, {Key: "gpg.program", Value: "kanbo-no-such-program"}})
	if _, err := bad.gitSigned(ctx, repo, "x", "commit", "-q", "--no-verify", "-m", "a"); err == nil {
		t.Error("the commit was not asked to be signed the way Kanbo's settings say")
	}
	if _, err := h.gitSigned(ctx, repo, "x", "commit", "-q", "--no-verify", "-m", "a"); err != nil {
		t.Errorf("without signing settings the commit failed: %v", err)
	}
}

// A real signed commit: Kanbo's settings name an SSH key the repository knows nothing about.
func TestGitConfigSignsCommit(t *testing.T) {
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen is not installed")
	}
	ctx := context.Background()
	repo := newRepo(t)
	key := filepath.Join(t.TempDir(), "id_test")
	if out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-C", "kanbo-test", "-f", key).CombinedOutput(); err != nil {
		t.Skipf("ssh-keygen could not make a key: %v %s", err, out)
	}
	h := host{}.withGitConfig([]store.GitSetting{
		{Key: "gpg.format", Value: "ssh"},
		{Key: "user.signingkey", Value: filepath.ToSlash(key)},
		{Key: "gpg.ssh.program", Value: filepath.ToSlash(keygen)},
		{Key: "commit.gpgsign", Value: "true"},
	})
	os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b"), 0o644)
	mustGit(t, repo, "add", "-A")
	if _, err := h.gitSigned(ctx, repo, "x", "commit", "-q", "--no-verify", "-m", "b"); err != nil {
		t.Fatal(err)
	}
	if raw := mustGit(t, repo, "cat-file", "commit", "HEAD"); !strings.Contains(raw, "gpgsig -----BEGIN SSH SIGNATURE-----") {
		t.Errorf("the commit is not signed:\n%s", raw)
	}
}

// The settings of a project's repository reach the step that works there: Kanbo's commit, and the agent,
// whose own git sees them as well.
func TestGitConfigReachesStep(t *testing.T) {
	repo := newRepo(t)
	h, coder, env := codingHarness(t, repo, store.Environment{Workdirs: []string{filepath.Dir(repo)}, AutoRun: true}, workOut("メモを足しました", "", ""))
	ctx := context.Background()
	p, err := h.st.SaveProject(ctx, store.Project{Name: "Kanbo", Repo: repo, EnvID: env.ID})
	if err != nil || len(p.Repos) != 1 {
		t.Fatalf("project: %+v %v", p, err)
	}
	if _, err := h.st.SetRepoGitConfig(ctx, p.Repos[0].ID, []store.GitSetting{{Key: "user.name", Value: "Kanbo Override"}, {Key: "kanbo-test.seen", Value: "yes"}}); err != nil {
		t.Fatal(err)
	}
	var agentSaw string
	coder.during = func() {
		req := coder.calls[len(coder.calls)-1]
		cmd := exec.Command("git", "config", "--get", "kanbo-test.seen")
		cmd.Dir, cmd.Env = req.Dir, append(os.Environ(), req.Env...)
		out, _ := cmd.Output()
		agentSaw = strings.TrimSpace(string(out))
	}
	h.add("リポジトリにメモを足して")
	h.drainAll()
	steps := h.steps()
	if steps[1].State == store.StepApproval {
		h.st.DecideStep(ctx, steps[1].ID, true)
		h.drainAll()
		steps = h.steps()
	}
	if steps[1].State != store.StepDone || len(coder.calls) != 1 {
		t.Fatalf("run: %s", stepSummary(steps))
	}
	if agentSaw != "yes" {
		t.Errorf("the agent's git saw %q (env %v)", agentSaw, coder.calls[0].Env)
	}
	if got := mustGit(t, repo, "log", "-1", "--format=%an", "--no-merges"); got != "Kanbo Override" {
		t.Errorf("Kanbo's commit was made by %q", got)
	}
	if got, _ := git(ctx, repo, "config", "--get", "kanbo-test.seen"); got != "" {
		t.Errorf("a setting was written into the repository: %q", got)
	}
}

func TestGitVersionAtLeast(t *testing.T) {
	for out, want := range map[string][2]bool{
		"git version 2.56.1.windows.1": {true, true},
		"git version 2.31.0":           {true, true},
		"git version 2.30.9":           {true, false},
		"git version 1.9":              {true, false},
		"nonsense":                     {false, false},
	} {
		known, ok := gitVersionAtLeast(out, minGitConfigEnv)
		if [2]bool{known, ok} != want {
			t.Errorf("%q: %v %v", out, known, ok)
		}
	}
}
