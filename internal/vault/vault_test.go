package vault_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kanbo/internal/store"
	"kanbo/internal/vault"
	"kanbo/internal/vault/vaulttest"
)

const commit = "tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\nauthor A <a@example.com> 1700000000 +0000\ncommitter A <a@example.com> 1700000000 +0000\n\n件名の行\n\n本文\n"

func open(t *testing.T) (*vault.Vault, *store.Store, *vaulttest.Soft) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	soft := vaulttest.New()
	return vault.New(st, `C:\Program Files\kanbo\kanbo.exe`, "http://127.0.0.1:1", soft), st, soft
}

// ticketOf picks the ticket out of what GitSigning hands to git.
func ticketOf(t *testing.T, env []string) string {
	t.Helper()
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "KANBO_SIGN_TICKET="); ok {
			return v
		}
	}
	t.Fatalf("no ticket in %v", env)
	return ""
}

// With no key chosen nothing about git changes; with one, git is pointed at Kanbo and given a ticket, and
// the signature made for it is one ssh-keygen accepts.
func TestCommitSigning(t *testing.T) {
	ctx := context.Background()
	v, st, _ := open(t)
	if opts, env := v.GitSigning(ctx, "step_1"); opts != nil || env != nil {
		t.Fatalf("signing without a chosen key: %v %v", opts, env)
	}
	c, err := v.CreateSigningKey(ctx, "  Kanbo の  コミット ")
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "Kanbo の コミット" || !strings.HasPrefix(c.Public, "ecdsa-sha2-nistp384 AAAA") || !strings.HasPrefix(vault.Fingerprint(c.Public), "SHA256:") {
		t.Fatalf("credential: %+v", c)
	}
	if err := st.SetSetting(ctx, store.SettingCommitSigning, c.ID); err != nil {
		t.Fatal(err)
	}
	opts, env := v.GitSigning(ctx, "step_1")
	joined := strings.Join(opts, " ")
	for _, want := range []string{"gpg.format=ssh", "gpg.ssh.program=C:/Program Files/kanbo/kanbo.exe", "user.signingkey=key::ecdsa-sha2-nistp384 AAAA", "commit.gpgsign=true"} {
		if !strings.Contains(joined, want) {
			t.Errorf("git options lack %q: %v", want, opts)
		}
	}
	sig, err := v.SignCommit(ctx, ticketOf(t, env), "git", []byte(commit))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(sig, []byte("-----BEGIN SSH SIGNATURE-----\n")) || !bytes.HasSuffix(sig, []byte("\n-----END SSH SIGNATURE-----\n")) {
		t.Fatalf("signature:\n%s", sig)
	}

	// The use is on record, with what was signed.
	uses, err := st.ListCredentialUses(ctx, 10)
	if err != nil || len(uses) != 1 || uses[0].Ref != "step_1" || uses[0].Note != "件名の行" || uses[0].Purpose != vault.PurposeCommit {
		t.Fatalf("uses: %+v %v", uses, err)
	}
	if got, _ := st.GetCredential(ctx, c.ID); got.Uses != 1 || got.LastUsedAt == 0 {
		t.Fatalf("credential after use: %+v", got)
	}

	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("no ssh-keygen to check the signature with")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "signers"), []byte("kanbo@example.com "+c.Public+"\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "sig"), sig, 0o600)
	verify := func(message string) error {
		cmd := exec.Command(keygen, "-Y", "verify", "-f", filepath.Join(dir, "signers"), "-I", "kanbo@example.com", "-n", "git", "-s", filepath.Join(dir, "sig"))
		cmd.Stdin = strings.NewReader(message)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return errors.New(string(out))
		}
		return nil
	}
	if err := verify(commit); err != nil {
		t.Fatalf("ssh-keygen does not accept the signature: %v", err)
	}
	if verify(commit+"x") == nil {
		t.Fatal("ssh-keygen accepts the signature for another message")
	}
}

// A ticket works once, for a while, and only for a commit under git's namespace.
func TestSignCommitRefuses(t *testing.T) {
	ctx := context.Background()
	v, st, _ := open(t)
	c, err := v.CreateSigningKey(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	st.SetSetting(ctx, store.SettingCommitSigning, c.ID)
	fresh := func() string {
		_, env := v.GitSigning(ctx, "x")
		return ticketOf(t, env)
	}
	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, vault.ErrRefused) {
			t.Errorf("%s: %v", what, err)
		}
	}
	_, err = v.SignCommit(ctx, "", "git", []byte(commit))
	refused("no ticket", err)
	_, err = v.SignCommit(ctx, "made-up", "git", []byte(commit))
	refused("a made-up ticket", err)
	_, err = v.SignCommit(ctx, fresh(), "file", []byte(commit))
	refused("another namespace", err)
	_, err = v.SignCommit(ctx, fresh(), "git", []byte("object 1234\ntype commit\ntag v1\n\nx\n"))
	refused("a tag", err)

	once := fresh()
	if _, err := v.SignCommit(ctx, once, "git", []byte(commit)); err != nil {
		t.Fatal(err)
	}
	_, err = v.SignCommit(ctx, once, "git", []byte(commit))
	refused("a ticket used twice", err)

	// A refused request uses its ticket up too.
	spent := fresh()
	v.SignCommit(ctx, spent, "file", []byte(commit))
	_, err = v.SignCommit(ctx, spent, "git", []byte(commit))
	refused("a ticket spent on a refused request", err)

	late := fresh()
	now := time.Now()
	v.Now = func() time.Time { return now.Add(3 * time.Minute) }
	_, err = v.SignCommit(ctx, late, "git", []byte(commit))
	refused("a ticket past its time", err)

	if uses, _ := st.ListCredentialUses(ctx, 10); len(uses) != 1 {
		t.Errorf("only what was signed is a use: %+v", uses)
	}
}

// Deleting destroys the key and stops Kanbo signing with it; what it signed stays on record.
func TestDelete(t *testing.T) {
	ctx := context.Background()
	v, st, soft := open(t)
	c, err := v.CreateSigningKey(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	st.SetSetting(ctx, store.SettingCommitSigning, c.ID)
	_, env := v.GitSigning(ctx, "x")
	if _, err := v.SignCommit(ctx, ticketOf(t, env), "git", []byte(commit)); err != nil {
		t.Fatal(err)
	}
	_, env = v.GitSigning(ctx, "y") // a ticket still out when the key goes
	if err := v.Delete(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if soft.Len() != 0 {
		t.Error("the key is still in the backend")
	}
	if id, _ := st.GetSetting(ctx, store.SettingCommitSigning); id != "" {
		t.Errorf("still chosen for commits: %q", id)
	}
	if opts, _ := v.GitSigning(ctx, "z"); opts != nil {
		t.Errorf("still signing: %v", opts)
	}
	if _, err := v.SignCommit(ctx, ticketOf(t, env), "git", []byte(commit)); err == nil {
		t.Error("signed with a deleted key")
	}
	if uses, _ := st.ListCredentialUses(ctx, 10); len(uses) != 1 || uses[0].CredentialName != "k" {
		t.Errorf("uses after delete: %+v", uses)
	}
	if err := v.Delete(ctx, c.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleting twice: %v", err)
	}
}

// A credential whose key is not in the backend (another machine's database) says so.
func TestCheck(t *testing.T) {
	ctx := context.Background()
	v, _, soft := open(t)
	c, err := v.CreateSigningKey(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Check(c); err != nil {
		t.Fatal(err)
	}
	soft.Delete(c.Handle)
	if err := v.Check(c); !errors.Is(err, vault.ErrNoKey) {
		t.Fatalf("check without the key: %v", err)
	}
	if _, err := v.CreateSigningKey(ctx, " "); !errors.Is(err, store.ErrBadInput) {
		t.Fatalf("a key without a name: %v", err)
	}
}
