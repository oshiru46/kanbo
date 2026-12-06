//go:build windows

package vault

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"testing"
)

// The real TPM: a key is made, signs, is found again by name, and is gone after deleting. Skipped where
// there is no TPM to ask (a build machine).
func TestTPM(t *testing.T) {
	b := NewTPM()
	if err := b.Available(); err != nil {
		t.Skip("no TPM key storage here: ", err)
	}
	raw := make([]byte, 6)
	rand.Read(raw)
	handle := "Kanbo-test-" + hex.EncodeToString(raw)
	pub, err := b.CreateKey(handle)
	if err != nil {
		t.Skip("this TPM makes no P-384 key: ", err)
	}
	t.Cleanup(func() { b.Delete(handle) })

	if _, err := b.CreateKey(handle); err == nil {
		t.Error("a second key under the same name")
	}
	again, err := b.PublicKey(handle)
	if err != nil || !pub.Equal(again) {
		t.Fatalf("the key read back: %v", err)
	}
	digest := sha512.Sum384([]byte("kanbo"))
	r, s, err := b.Sign(handle, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if !ecdsa.Verify(pub, digest[:], r, s) {
		t.Fatal("the TPM's signature does not verify")
	}
	if line, err := PublicLine(pub, "test"); err != nil || Fingerprint(line) == "" {
		t.Fatalf("public line: %q %v", line, err)
	}

	if err := b.Delete(handle); err != nil {
		t.Fatal(err)
	}
	if _, err := b.PublicKey(handle); !errors.Is(err, ErrNoKey) {
		t.Fatalf("after deleting: %v", err)
	}
	if err := b.Delete(handle); err != nil {
		t.Fatalf("deleting a key that is gone: %v", err)
	}
}
