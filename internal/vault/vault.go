// Package vault keeps the credentials Kanbo uses in the user's name and is the only thing that uses them.
//
// A credential is never handed out. Whoever needs one asks the vault to do the thing with it (sign this
// commit), and the vault does it, if the request is one it expects, and writes down that it did. The secret
// part stays with a Backend that cannot give it away either: the TPM generates the key and keeps it.
//
// Today there is one kind of credential, the key Kanbo signs its own commits with. Others (an API token,
// say) are meant to fit the same shape: a Kind that says what may be done with it, a Backend that keeps its
// secret (for a token: sealed by a key in the TPM, the sealed bytes stored beside the row), an operation on
// Vault that uses it without returning it, and a line in the record of uses. The store and the screen
// already treat credentials as a list of kinds for that reason.
package vault

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"kanbo/internal/store"
)

// Kinds of credential.
const (
	// KindSigningKey is a key that signs git commits (SSH signature, ECDSA P-384).
	KindSigningKey = "signing-key"
)

// Backends: what keeps the secret part.
const (
	BackendTPM = "tpm"
)

// What a credential was used for, in the record of uses.
const PurposeCommit = "commit"

// ErrNoKey is a backend not having the key a credential points to: the TPM was cleared, or the database was
// brought over from another machine or Windows user.
var ErrNoKey = errors.New("鍵がこの PC の TPM に見つかりません")

// ErrRefused is the vault declining a use it was not expecting.
var ErrRefused = errors.New("vault: refused")

// Backend keeps signing keys and signs with them. handle is the name the backend knows a key by.
type Backend interface {
	Name() string
	// Available says why keys cannot be kept here, or nil.
	Available() error
	// CreateKey makes a new P-384 key that cannot leave the backend.
	CreateKey(handle string) (*ecdsa.PublicKey, error)
	PublicKey(handle string) (*ecdsa.PublicKey, error)
	// Sign signs a digest (ECDSA).
	Sign(handle string, digest []byte) (r, s *big.Int, err error)
	// Delete destroys the key. A key that is already gone is not an error.
	Delete(handle string) error
}

// How long git has to come back with the ticket it was given: the time between starting git and git
// starting the signing program.
const ticketLife = 2 * time.Minute

type ticket struct {
	credential, purpose, ref string
	expires                  time.Time
}

type Vault struct {
	Store *store.Store
	// Program is this Kanbo's executable, which git is told to sign with (`kanbo sign`); URL is where that
	// program finds this Kanbo.
	Program, URL string
	Now          func() time.Time

	backends map[string]Backend
	mu       sync.Mutex
	tickets  map[string]ticket
}

// New makes the vault with the backends this machine has.
func New(st *store.Store, program, url string, backends ...Backend) *Vault {
	v := &Vault{Store: st, Program: program, URL: url, Now: time.Now, backends: map[string]Backend{}, tickets: map[string]ticket{}}
	if len(backends) == 0 {
		backends = []Backend{NewTPM()}
	}
	for _, b := range backends {
		v.backends[b.Name()] = b
	}
	return v
}

// Available says why no key can be made on this machine, or nil.
func (v *Vault) Available() error {
	b, ok := v.backends[BackendTPM]
	if !ok {
		return errors.New("TPM を使う仕組みがありません")
	}
	return b.Available()
}

// CreateSigningKey has the TPM make a new key for signing commits and records it under name.
func (v *Vault) CreateSigningKey(ctx context.Context, name string) (store.Credential, error) {
	name, err := store.CleanCredentialName(name)
	if err != nil {
		return store.Credential{}, err
	}
	b := v.backends[BackendTPM]
	if b == nil {
		return store.Credential{}, errors.New("TPM を使う仕組みがありません")
	}
	c := store.Credential{ID: store.NewCredentialID(), Name: name, Kind: KindSigningKey, Backend: b.Name()}
	c.Handle = "Kanbo-" + c.ID
	pub, err := b.CreateKey(c.Handle)
	if err != nil {
		return store.Credential{}, fmt.Errorf("TPM に鍵を作れませんでした（%w）", err)
	}
	if c.Public, err = PublicLine(pub, "kanbo-"+c.ID); err == nil {
		c, err = v.Store.AddCredential(ctx, c)
	}
	if err != nil {
		// A key nothing points to would stay in the TPM for ever.
		if derr := b.Delete(c.Handle); derr != nil {
			slog.Warn("vault: a key that could not be recorded is left in the TPM", "handle", c.Handle, "err", derr)
		}
		return store.Credential{}, err
	}
	return c, nil
}

// Delete destroys a credential's secret and forgets the credential. There is no way back: what the key
// signed stays verifiable with its public part, which the caller should have kept if that matters.
func (v *Vault) Delete(ctx context.Context, id string) error {
	c, err := v.Store.GetCredential(ctx, id)
	if err != nil {
		return err
	}
	if b := v.backends[c.Backend]; b != nil {
		if err := b.Delete(c.Handle); err != nil {
			return fmt.Errorf("TPM の鍵を消せませんでした（%w）", err)
		}
	}
	return v.Store.DeleteCredential(ctx, id)
}

// Check says whether a credential can still be used: whether its secret part is where the row says.
func (v *Vault) Check(c store.Credential) error {
	b := v.backends[c.Backend]
	if b == nil {
		return errors.New("この鍵の保管先（" + c.Backend + "）を、この Kanbo は扱えません")
	}
	_, err := b.PublicKey(c.Handle)
	return err
}

// GitSigning returns what makes one git command sign the commit it creates with the key chosen for Kanbo's
// commits: options to put before the git subcommand, and environment variables for git. Both are nil when
// no key is chosen; the command then follows the repository's own settings. ref says what the commit is for
// and goes into the record. What is returned is good for one commit, made right away.
func (v *Vault) GitSigning(ctx context.Context, ref string) (opts, env []string) {
	id, err := v.Store.GetSetting(ctx, store.SettingCommitSigning)
	if err != nil || id == "" {
		return nil, nil
	}
	c, err := v.Store.GetCredential(ctx, id)
	if err != nil || c.Kind != KindSigningKey {
		slog.Warn("vault: the key chosen for commits cannot be used", "credential", id, "err", err)
		return nil, nil
	}
	// git is given the public key itself ("key::"), and Kanbo as the program that signs. The program gets no
	// key: it brings the ticket back to this process, which is where the signing happens.
	opts = []string{
		"-c", "gpg.format=ssh",
		"-c", "gpg.ssh.program=" + filepath.ToSlash(v.Program),
		"-c", "user.signingkey=key::" + strings.Join(strings.Fields(c.Public)[:2], " "), // without the comment
		"-c", "commit.gpgsign=true",
	}
	return opts, []string{"KANBO_URL=" + v.URL, "KANBO_SIGN_TICKET=" + v.issue(c.ID, PurposeCommit, ref)}
}

func (v *Vault) issue(credential, purpose, ref string) string {
	b := make([]byte, 24)
	rand.Read(b)
	id := hex.EncodeToString(b)
	now := v.Now()
	v.mu.Lock()
	defer v.mu.Unlock()
	for k, t := range v.tickets {
		if now.After(t.expires) {
			delete(v.tickets, k)
		}
	}
	v.tickets[id] = ticket{credential: credential, purpose: purpose, ref: ref, expires: now.Add(ticketLife)}
	return id
}

// redeem takes a ticket out of use and returns what it was for.
func (v *Vault) redeem(id string) (ticket, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	t, ok := v.tickets[id]
	delete(v.tickets, id)
	return t, ok && id != "" && !v.Now().After(t.expires)
}

// SignCommit signs a commit for the git command that was given the ticket, and returns the signature as git
// stores it. A ticket works once. Nothing but a commit is signed, and only under git's namespace: the key is
// for Kanbo's commits, and a signature over anything else could be passed off as something it is not.
func (v *Vault) SignCommit(ctx context.Context, ticketID, namespace string, message []byte) ([]byte, error) {
	t, ok := v.redeem(ticketID)
	switch {
	case !ok || t.purpose != PurposeCommit:
		return nil, fmt.Errorf("%w: この署名は Kanbo が頼んだものではありません（チケットがないか、期限切れです）", ErrRefused)
	case namespace != gitNamespace:
		return nil, fmt.Errorf("%w: git の署名以外には使えません", ErrRefused)
	case !bytes.HasPrefix(message, []byte("tree ")):
		return nil, fmt.Errorf("%w: コミット以外には署名しません", ErrRefused)
	}
	c, err := v.Store.GetCredential(ctx, t.credential)
	if err != nil {
		return nil, err
	}
	b := v.backends[c.Backend]
	if b == nil || c.Kind != KindSigningKey {
		return nil, fmt.Errorf("%w: 署名に使える鍵ではありません", ErrRefused)
	}
	pub, _, err := parsePublicLine(c.Public)
	if err != nil {
		return nil, err
	}
	digest := sha512.Sum384(signedData(namespace, message)) // ECDSA on P-384 goes with SHA-384
	r, s, err := b.Sign(c.Handle, digest[:])
	if err != nil {
		return nil, fmt.Errorf("TPM で署名できませんでした（%w）", err)
	}
	// What the TPM returns is checked against the public key on record before it goes into a commit: a key
	// that was swapped under the same name would otherwise sign in this credential's name.
	if !ecdsa.Verify(pub, digest[:], r, s) {
		return nil, errors.New("TPM の鍵が、記録してある公開鍵と一致しません")
	}
	sig, err := armor(pub, namespace, r, s)
	if err != nil {
		return nil, err
	}
	if err := v.Store.RecordCredentialUse(ctx, c, t.purpose, t.ref, subject(message)); err != nil {
		return nil, err // a use that cannot be written down does not happen
	}
	return sig, nil
}

// subject is the first line of a commit's message.
func subject(commit []byte) string {
	_, msg, _ := strings.Cut(string(commit), "\n\n")
	line, _, _ := strings.Cut(strings.TrimSpace(msg), "\n")
	if r := []rune(line); len(r) > 120 {
		line = string(r[:120]) + "…"
	}
	return strings.ToValidUTF8(line, "?")
}
