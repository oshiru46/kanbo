package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// fakeSigner stands in for the vault: what it hands out is visible in the commit, and it counts.
type fakeSigner struct {
	refs []string
	off  bool
	opts []string // instead of the usual ones
}

func (f *fakeSigner) GitSigning(_ context.Context, ref string) (opts, env []string) {
	f.refs = append(f.refs, ref)
	if f.off {
		return nil, nil
	}
	if f.opts != nil {
		return f.opts, nil
	}
	return []string{"-c", "user.name=From Signer"}, []string{"GIT_COMMITTER_EMAIL=signer@example.com"}
}

// A command that commits gets the signer's options and variables; every other command, and a host that is
// not this machine, gets nothing of it.
func TestGitSigned(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	mustGit(t, repo, "init", "-q")
	mustGit(t, repo, "config", "user.name", "Human")
	mustGit(t, repo, "config", "user.email", "human@example.com")
	mustGit(t, repo, "config", "commit.gpgsign", "false")
	write := func(name string) {
		os.WriteFile(filepath.Join(repo, name), []byte(name), 0o644)
		mustGit(t, repo, "add", "-A")
	}
	who := func() string {
		out, err := git(ctx, repo, "log", "-1", "--format=%an %ce")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	s := &fakeSigner{}
	h := host{signer: s}
	write("a")
	if _, err := h.gitSigned(ctx, repo, "step_1", "commit", "-q", "--no-verify", "-m", "a"); err != nil {
		t.Fatal(err)
	}
	if got := who(); got != "From Signer signer@example.com" {
		t.Errorf("a signed commit was made as %q", got)
	}
	write("b")
	if _, err := h.gitAllSigned(ctx, repo, "step_2", "commit", "-q", "--no-verify", "-m", "b"); err != nil {
		t.Fatal(err)
	}
	if got := who(); got != "From Signer signer@example.com" {
		t.Errorf("a signed commit (all output) was made as %q", got)
	}
	// An ordinary command does not ask the signer.
	write("c")
	if _, err := h.git(ctx, repo, "commit", "-q", "--no-verify", "-m", "c"); err != nil {
		t.Fatal(err)
	}
	if got := who(); got != "Human human@example.com" {
		t.Errorf("an ordinary commit was made as %q", got)
	}
	if len(s.refs) != 2 || s.refs[0] != "step_1" || s.refs[1] != "step_2" {
		t.Errorf("the signer was asked for %v", s.refs)
	}

	// No key chosen: as if there were no signer.
	s.off = true
	write("d")
	if _, err := h.gitSigned(ctx, repo, "step_3", "commit", "-q", "--no-verify", "-m", "d"); err != nil {
		t.Fatal(err)
	}
	if got := who(); got != "Human human@example.com" {
		t.Errorf("with no key chosen the commit was made as %q", got)
	}

	// In a distribution the key is out of reach: the signer is not even asked.
	s.off, s.refs = false, nil
	if sg := (host{distro: "Ubuntu", signer: s}).signing(ctx, "x"); sg.on() || len(s.refs) != 0 {
		t.Errorf("signing outside this machine: %+v, asked %v", sg, s.refs)
	}
	// Hosts are told apart by where they are (see branchGroups); the signer must not get in the way.
	if (host{signer: s}) != (host{signer: s}) {
		t.Error("two hosts of this machine differ")
	}
}

// The merge commit Kanbo makes without touching files is signed with Kanbo's key too, and only when it is
// the real one (the trial merge before it is not).
func TestMergeCommitSigned(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	mustGit(t, repo, "init", "-q", "-b", "main")
	mustGit(t, repo, "config", "user.name", "Human")
	mustGit(t, repo, "config", "user.email", "human@example.com")
	mustGit(t, repo, "config", "commit.gpgsign", "false")
	commit := func(name string) {
		os.WriteFile(filepath.Join(repo, name), []byte(name), 0o644)
		mustGit(t, repo, "add", "-A")
		mustGit(t, repo, "commit", "-q", "--no-verify", "-m", name)
	}
	commit("base")
	mustGit(t, repo, "switch", "-q", "-c", "kanbo/work")
	commit("work")
	mustGit(t, repo, "switch", "-q", "main")
	commit("main")
	from, _ := git(ctx, repo, "rev-parse", "refs/heads/main")

	// The stand-in names a signing program that does not exist: a merge that is really asked to be signed
	// with the signer's settings must fail on it.
	s := &fakeSigner{opts: []string{"-c", "gpg.format=openpgp", "-c", "gpg.program=kanbo-no-such-program"}}
	h := host{signer: s}
	if _, err := mergeCommit(ctx, h, repo, from, "kanbo/work", false); err != nil || len(s.refs) != 0 {
		t.Fatalf("the trial merge asked the signer: %v %v", s.refs, err)
	}
	if _, err := mergeCommit(ctx, h, repo, from, "kanbo/work", true); err == nil {
		t.Error("the merge was not asked to be signed with the signer's settings")
	}
	if len(s.refs) != 1 || s.refs[0] != "merge kanbo/work" {
		t.Errorf("the signer was asked for %v", s.refs)
	}
}
