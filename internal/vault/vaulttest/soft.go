// Package vaulttest has a stand-in for the TPM, for tests: keys in memory, gone with the process.
package vaulttest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"math/big"
	"sync"

	"kanbo/internal/vault"
)

// Soft keeps P-384 keys in memory under the name the TPM backend goes by.
type Soft struct {
	mu   sync.Mutex
	keys map[string]*ecdsa.PrivateKey
}

func New() *Soft { return &Soft{keys: map[string]*ecdsa.PrivateKey{}} }

func (*Soft) Name() string     { return vault.BackendTPM }
func (*Soft) Available() error { return nil }

func (s *Soft) CreateKey(handle string) (*ecdsa.PublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.keys[handle]; ok {
		return nil, errors.New("a key of that name is already there")
	}
	k, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, err
	}
	s.keys[handle] = k
	return &k.PublicKey, nil
}

func (s *Soft) key(handle string) (*ecdsa.PrivateKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k, ok := s.keys[handle]; ok {
		return k, nil
	}
	return nil, vault.ErrNoKey
}

func (s *Soft) PublicKey(handle string) (*ecdsa.PublicKey, error) {
	k, err := s.key(handle)
	if err != nil {
		return nil, err
	}
	return &k.PublicKey, nil
}

func (s *Soft) Sign(handle string, digest []byte) (*big.Int, *big.Int, error) {
	k, err := s.key(handle)
	if err != nil {
		return nil, nil, err
	}
	return ecdsa.Sign(rand.Reader, k, digest)
}

func (s *Soft) Delete(handle string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.keys, handle)
	return nil
}

// Len is how many keys there are.
func (s *Soft) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.keys)
}
