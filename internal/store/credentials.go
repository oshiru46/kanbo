package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Credentials are what Kanbo uses in the user's name: today the key its own commits are signed with, later
// API tokens and the like. The secret part of one is never in this database in a form that can be used
// elsewhere. It stays with a backend (the TPM), and the row only says where: enough to use the credential,
// not to copy it. Every use is written down (credential_uses), so the user can see what was done with it.
// internal/vault is the only thing that uses them; nothing else should read Handle.

// SettingCommitSigning names the credential Kanbo's own commits are signed with. Empty: Kanbo's commits
// follow the repository's git settings, like anyone's.
const SettingCommitSigning = "commit_signing_credential"

// MaxCredentialName is how long a credential's name may be.
const MaxCredentialName = 60

// How many uses are kept; older ones are dropped.
const keptCredentialUses = 1000

type Credential struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Kind is what it is and so what can be done with it (vault.KindSigningKey, …).
	Kind string `json:"kind"`
	// Backend is what keeps the secret part (vault.BackendTPM, …); Handle is how the backend finds it.
	Backend string `json:"backend"`
	Handle  string `json:"-"`
	// Public is the part anyone may see: for a signing key, its public key as one SSH line.
	Public     string `json:"public"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt int64  `json:"last_used_at"`
	Uses       int    `json:"uses"`
}

// CredentialUse is one time a credential was used. It outlives the credential, so it carries its name.
type CredentialUse struct {
	At             int64  `json:"at"`
	CredentialID   string `json:"credential_id"`
	CredentialName string `json:"credential_name"`
	// Purpose is what it was used for ("commit"); Ref what for exactly (a step, a merged branch); Note what
	// was signed or sent, in a few words.
	Purpose string `json:"purpose"`
	Ref     string `json:"ref"`
	Note    string `json:"note"`
}

const credentialCols = `id,name,kind,backend,handle,public,created_at,last_used_at,uses`

func scanCredential(row interface{ Scan(...any) error }) (Credential, error) {
	var c Credential
	err := row.Scan(&c.ID, &c.Name, &c.Kind, &c.Backend, &c.Handle, &c.Public, &c.CreatedAt, &c.LastUsedAt, &c.Uses)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// NewCredentialID makes the id of a credential that is about to be created: its secret part is made first,
// under a name that comes from the id.
func NewCredentialID() string { return newID("cred") }

// CleanCredentialName brings a name into the form it is stored in, or says why it cannot be used.
func CleanCredentialName(name string) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	switch {
	case name == "":
		return "", fmt.Errorf("%w: 名前を入れてください", ErrBadInput)
	case len([]rune(name)) > MaxCredentialName:
		return "", fmt.Errorf("%w: 名前は%d文字までです", ErrBadInput, MaxCredentialName)
	}
	return name, nil
}

// AddCredential records a credential whose secret part the backend already holds. c.ID comes from
// NewCredentialID.
func (s *Store) AddCredential(ctx context.Context, c Credential) (Credential, error) {
	name, err := CleanCredentialName(c.Name)
	if err != nil {
		return Credential{}, err
	}
	if c.ID == "" || c.Kind == "" || c.Backend == "" || c.Handle == "" {
		return Credential{}, fmt.Errorf("%w: incomplete credential", ErrBadInput)
	}
	c.Name, c.CreatedAt, c.LastUsedAt, c.Uses = name, nowMS(), 0, 0
	_, err = s.db.ExecContext(ctx, `INSERT INTO credentials(`+credentialCols+`) VALUES(?,?,?,?,?,?,?,0,0)`,
		c.ID, c.Name, c.Kind, c.Backend, c.Handle, c.Public, c.CreatedAt)
	return c, err
}

// ListCredentials returns the credentials, oldest first.
func (s *Store) ListCredentials(ctx context.Context) ([]Credential, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+credentialCols+` FROM credentials ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Credential{}
	for rows.Next() {
		c, err := scanCredential(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) GetCredential(ctx context.Context, id string) (Credential, error) {
	return scanCredential(s.db.QueryRowContext(ctx, `SELECT `+credentialCols+` FROM credentials WHERE id=?`, id))
}

// DeleteCredential forgets a credential, and stops using it for whatever it was chosen for. What it was used
// for stays on record.
func (s *Store) DeleteCredential(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM credentials WHERE id=?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM settings WHERE key=? AND value=?`, SettingCommitSigning, id)
		return err
	})
}

// RecordCredentialUse writes down that a credential was used.
func (s *Store) RecordCredentialUse(ctx context.Context, c Credential, purpose, ref, note string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		now := nowMS()
		if _, err := tx.ExecContext(ctx, `UPDATE credentials SET last_used_at=?, uses=uses+1 WHERE id=?`, now, c.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO credential_uses(credential_id,credential_name,at,purpose,ref,note) VALUES(?,?,?,?,?,?)`,
			c.ID, c.Name, now, purpose, ref, note); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM credential_uses WHERE id <= (SELECT MAX(id) FROM credential_uses) - ?`, keptCredentialUses)
		return err
	})
}

// ListCredentialUses returns the latest uses of all credentials, newest first.
func (s *Store) ListCredentialUses(ctx context.Context, limit int) ([]CredentialUse, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at,credential_id,credential_name,purpose,ref,note FROM credential_uses ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CredentialUse{}
	for rows.Next() {
		var u CredentialUse
		if err := rows.Scan(&u.At, &u.CredentialID, &u.CredentialName, &u.Purpose, &u.Ref, &u.Note); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
