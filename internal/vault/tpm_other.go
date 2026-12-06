//go:build !windows

package vault

import (
	"crypto/ecdsa"
	"errors"
	"math/big"
)

var errNoTPM = errors.New("この OS では TPM の鍵をまだ扱えません（Windows だけです）")

type tpm struct{}

// NewTPM is the backend that keeps keys in this machine's TPM. Only Windows has one so far.
func NewTPM() Backend { return tpm{} }

func (tpm) Name() string                                 { return BackendTPM }
func (tpm) Available() error                             { return errNoTPM }
func (tpm) CreateKey(string) (*ecdsa.PublicKey, error)   { return nil, errNoTPM }
func (tpm) PublicKey(string) (*ecdsa.PublicKey, error)   { return nil, errNoTPM }
func (tpm) Sign(string, []byte) (r, s *big.Int, _ error) { return nil, nil, errNoTPM }
func (tpm) Delete(string) error                          { return errNoTPM }
