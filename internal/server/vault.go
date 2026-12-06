package server

import (
	"encoding/base64"
	"errors"
	"net/http"

	"kanbo/internal/store"
	"kanbo/internal/vault"
)

// The vault's screen and its one working entrance: the credentials Kanbo keeps (today: keys in the TPM that
// sign its commits), which of them Kanbo's commits are signed with, what each was used for, and the call by
// which `kanbo sign`, started by git, has a commit signed.

func (s *Server) vaultRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/vault", s.vaultState)
	mux.HandleFunc("POST /api/vault/keys", s.vaultCreateKey)
	mux.HandleFunc("DELETE /api/vault/credentials/{id}", s.vaultDelete)
	mux.HandleFunc("PUT /api/vault/commit-signing", s.vaultCommitSigning)
	mux.HandleFunc("POST /api/vault/sign", s.vaultSign)
}

// credentialView is a credential as the screen shows it.
type credentialView struct {
	store.Credential
	Fingerprint string `json:"fingerprint"`
	// Problem says why it cannot be used right now (its key is not in this machine's TPM); empty when it can.
	Problem string `json:"problem"`
}

func (s *Server) noVault(w http.ResponseWriter) bool {
	if s.Vault == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "この Kanbo では鍵の管理が有効になっていません"})
		return true
	}
	return false
}

func (s *Server) vaultState(w http.ResponseWriter, r *http.Request) {
	if s.noVault(w) {
		return
	}
	creds, err := s.Store.ListCredentials(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	views := []credentialView{}
	for _, c := range creds {
		v := credentialView{Credential: c, Fingerprint: vault.Fingerprint(c.Public)}
		if err := s.Vault.Check(c); err != nil {
			v.Problem = err.Error()
		}
		views = append(views, v)
	}
	uses, err := s.Store.ListCredentialUses(r.Context(), 30)
	if err != nil {
		writeErr(w, err)
		return
	}
	signing, err := s.Store.GetSetting(r.Context(), store.SettingCommitSigning)
	if err != nil {
		writeErr(w, err)
		return
	}
	unavailable := ""
	if err := s.Vault.Available(); err != nil {
		unavailable = err.Error()
	}
	writeJSON(w, http.StatusOK, map[string]any{"credentials": views, "uses": uses, "commit_signing": signing, "unavailable": unavailable})
}

func (s *Server) vaultCreateKey(w http.ResponseWriter, r *http.Request) {
	if s.noVault(w) {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	c, err := s.Vault.CreateSigningKey(r.Context(), in.Name)
	if err != nil {
		if errors.Is(err, store.ErrBadInput) {
			writeErr(w, err)
		} else {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		}
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]any{"credential": credentialView{Credential: c, Fingerprint: vault.Fingerprint(c.Public)}})
}

func (s *Server) vaultDelete(w http.ResponseWriter, r *http.Request) {
	if s.noVault(w) {
		return
	}
	if err := s.Vault.Delete(r.Context(), r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, err)
		} else {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		}
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// vaultCommitSigning chooses the key Kanbo's commits are signed with; an empty id means none, and Kanbo's
// commits then follow each repository's own settings.
func (s *Server) vaultCommitSigning(w http.ResponseWriter, r *http.Request) {
	if s.noVault(w) {
		return
	}
	var in struct {
		ID string `json:"id"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.ID != "" {
		c, err := s.Store.GetCredential(r.Context(), in.ID)
		if err != nil {
			writeErr(w, err)
			return
		}
		if c.Kind != vault.KindSigningKey {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "署名に使える鍵ではありません"})
			return
		}
		// A key that cannot sign would make every commit of Kanbo's fail.
		if err := s.Vault.Check(c); err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "この鍵は今は使えません：" + err.Error()})
			return
		}
	}
	if err := s.Store.SetSetting(r.Context(), store.SettingCommitSigning, in.ID); err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]string{"commit_signing": in.ID})
}

// vaultSign signs a commit for a git command that Kanbo started and gave a ticket. Anyone on this machine
// can call it; what it does without a ticket of Kanbo's is refuse.
func (s *Server) vaultSign(w http.ResponseWriter, r *http.Request) {
	if s.noVault(w) {
		return
	}
	var in struct {
		Ticket    string `json:"ticket"`
		Namespace string `json:"namespace"`
		Message   string `json:"message"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	message, err := base64.StdEncoding.DecodeString(in.Message)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "message must be base64"})
		return
	}
	sig, err := s.Vault.SignCommit(r.Context(), in.Ticket, in.Namespace, message)
	switch {
	case errors.Is(err, vault.ErrRefused):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
	case err != nil:
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
	default:
		s.Hub.Notify()
		writeJSON(w, http.StatusOK, map[string]string{"signature": string(sig)})
	}
}
