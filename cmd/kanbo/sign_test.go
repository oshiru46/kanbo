package main

import (
	"context"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"kanbo/internal/llm"
	"kanbo/internal/server"
	"kanbo/internal/store"
	"kanbo/internal/vault"
	"kanbo/internal/vault/vaulttest"
)

func TestMain(m *testing.M) {
	// git starts this test program as the one that signs (see TestSignCommand), the way it starts kanbo.exe:
	// what main does with those arguments is what happens here.
	if args, ok := signArgs(os.Args[1:]); ok {
		os.Exit(signMain(args, os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// The whole way round with a real git: git is given what the vault hands out, starts `kanbo sign`, which
// has the running Kanbo sign, and the commit carries a signature git itself accepts. (The key is a stand-in
// for the TPM's; the TPM has its own test.)
func TestSignCommand(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	t.Run("stand-in", func(t *testing.T) { signCommand(t, vaulttest.New()) })
	// And with the key where it really is, on a machine that has a TPM.
	t.Run("tpm", func(t *testing.T) {
		if err := vault.NewTPM().Available(); err != nil {
			t.Skip("no TPM key storage here: ", err)
		}
		signCommand(t, vault.NewTPM())
	})
}

func signCommand(t *testing.T, backend vault.Backend) {
	_, real := backend.(*vaulttest.Soft)
	real = !real
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(nil)
	_, port, _ := net.SplitHostPort(ts.Listener.Addr().String())
	v := vault.New(st, exe, "http://127.0.0.1:"+port, backend)
	ts.Config.Handler = (&server.Server{Store: st, Hub: server.NewHub(), Wake: func() {}, UI: fstest.MapFS{}, Port: port, Agents: &llm.Registry{}, Vault: v}).Handler()
	ts.Start()
	t.Cleanup(ts.Close)

	c, err := v.CreateSigningKey(ctx, "test")
	if err != nil {
		if real {
			t.Skip("this TPM makes no P-384 key: ", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { v.Delete(ctx, c.ID) }) // the TPM keeps what is not deleted
	if err := st.SetSetting(ctx, store.SettingCommitSigning, c.ID); err != nil {
		t.Fatal(err)
	}

	repo := t.TempDir()
	signers := filepath.Join(t.TempDir(), "signers")
	os.WriteFile(signers, []byte("kanbo@example.com "+c.Public+"\n"), 0o600)
	// Nothing of the machine's own git settings: no signing of the user's, no other program.
	base := append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Kanbo", "GIT_AUTHOR_EMAIL=kanbo@example.com", "GIT_COMMITTER_NAME=Kanbo", "GIT_COMMITTER_EMAIL=kanbo@example.com")
	git := func(env []string, args ...string) (string, error) {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(append([]string{}, base...), env...)
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := git(nil, "init", "-q"); err != nil {
		t.Fatal(out)
	}
	commit := func(env []string, opts []string, name string) (string, error) {
		os.WriteFile(filepath.Join(repo, name), []byte(name), 0o644)
		if out, err := git(nil, "add", "-A"); err != nil {
			t.Fatal(out)
		}
		return git(env, append(append([]string{}, opts...), "commit", "-q", "-m", "変更 "+name)...)
	}

	opts, env := v.GitSigning(ctx, "step_e2e")
	if out, err := commit(env, opts, "a.txt"); err != nil {
		t.Fatalf("signed commit: %v\n%s", err, out)
	}
	raw, _ := git(nil, "cat-file", "commit", "HEAD")
	if !strings.Contains(raw, "gpgsig -----BEGIN SSH SIGNATURE-----") {
		t.Fatalf("the commit carries no signature:\n%s", raw)
	}
	if uses, _ := st.ListCredentialUses(ctx, 5); len(uses) != 1 || uses[0].Ref != "step_e2e" || uses[0].Note != "変更 a.txt" {
		t.Errorf("uses: %+v", uses)
	}
	if _, err := exec.LookPath("ssh-keygen"); err == nil {
		if out, err := git(nil, "-c", "gpg.format=ssh", "-c", "gpg.ssh.allowedSignersFile="+filepath.ToSlash(signers), "verify-commit", "HEAD"); err != nil {
			t.Errorf("git does not accept the signature: %v\n%s", err, out)
		}
	}

	// The same options a second time: the ticket is spent, so nothing is signed and git makes no commit.
	if out, err := commit(env, opts, "b.txt"); err == nil {
		t.Errorf("a commit signed on a spent ticket:\n%s", out)
	}
	// And without a ticket at all, as when anyone else starts the program.
	if out, err := commit(nil, opts, "b.txt"); err == nil || !strings.Contains(out, "kanbo sign") {
		t.Errorf("a commit signed without a ticket: %v\n%s", err, out)
	}
	if n, _ := git(nil, "rev-list", "--count", "HEAD"); n != "1" {
		t.Errorf("commits: %s", n)
	}
}
