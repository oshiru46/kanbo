package vault

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math/big"
	"strings"
)

// The SSH formats a signing key is shown and used in: the public key line (as in authorized_keys and in
// GitHub's "signing key" field) and the signature git stores in a commit (PROTOCOL.sshsig of OpenSSH).
// Only what Kanbo's own keys need is here: ECDSA on P-384.

const (
	sshKeyType = "ecdsa-sha2-nistp384"
	sshCurve   = "nistp384"
	// Namespace git signs commits and tags under.
	gitNamespace = "git"
)

func sshString(b *bytes.Buffer, s []byte) {
	binary.Write(b, binary.BigEndian, uint32(len(s)))
	b.Write(s)
}

// sshMpint writes a non-negative number the way SSH does: no leading zeros, and one zero byte in front when
// the top bit is set (it would read as negative otherwise).
func sshMpint(b *bytes.Buffer, n *big.Int) {
	raw := n.Bytes()
	if len(raw) > 0 && raw[0]&0x80 != 0 {
		raw = append([]byte{0}, raw...)
	}
	sshString(b, raw)
}

// publicBlob is the public key in SSH's wire form.
func publicBlob(pub *ecdsa.PublicKey) ([]byte, error) {
	if pub == nil || pub.Curve != elliptic.P384() {
		return nil, errors.New("vault: only P-384 keys are supported")
	}
	point := make([]byte, 1+2*48)
	point[0] = 4 // uncompressed
	pub.X.FillBytes(point[1:49])
	pub.Y.FillBytes(point[49:])
	var b bytes.Buffer
	sshString(&b, []byte(sshKeyType))
	sshString(&b, []byte(sshCurve))
	sshString(&b, point)
	return b.Bytes(), nil
}

// PublicLine is the key as one line, "ecdsa-sha2-nistp384 AAAA… comment": what is given to GitHub and written
// into an allowed-signers file.
func PublicLine(pub *ecdsa.PublicKey, comment string) (string, error) {
	blob, err := publicBlob(pub)
	if err != nil {
		return "", err
	}
	line := sshKeyType + " " + base64.StdEncoding.EncodeToString(blob)
	if comment = strings.Join(strings.Fields(comment), "-"); comment != "" {
		line += " " + comment
	}
	return line, nil
}

// parsePublicLine reads back what PublicLine wrote.
func parsePublicLine(line string) (*ecdsa.PublicKey, []byte, error) {
	f := strings.Fields(line)
	if len(f) < 2 || f[0] != sshKeyType {
		return nil, nil, errors.New("vault: not an " + sshKeyType + " key")
	}
	blob, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil {
		return nil, nil, errors.New("vault: the public key is not readable")
	}
	rest := blob
	next := func() []byte {
		if len(rest) < 4 {
			return nil
		}
		n := binary.BigEndian.Uint32(rest)
		if uint32(len(rest)-4) < n {
			rest = nil
			return nil
		}
		s := rest[4 : 4+n]
		rest = rest[4+n:]
		return s
	}
	if string(next()) != sshKeyType || string(next()) != sshCurve {
		return nil, nil, errors.New("vault: not an " + sshKeyType + " key")
	}
	point := next()
	if len(point) != 97 || point[0] != 4 {
		return nil, nil, errors.New("vault: the public key is not readable")
	}
	pub := &ecdsa.PublicKey{Curve: elliptic.P384(), X: new(big.Int).SetBytes(point[1:49]), Y: new(big.Int).SetBytes(point[49:])}
	return pub, blob, nil
}

// Fingerprint is the short name of a key that ssh-keygen -l and GitHub show: "SHA256:…".
func Fingerprint(publicLine string) string {
	_, blob, err := parsePublicLine(publicLine)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// signedData is what the key really signs for a message: not the message itself but this wrapping of its
// hash, which ties the signature to the namespace so it cannot be passed off as one made for something else.
func signedData(namespace string, message []byte) []byte {
	sum := sha512.Sum512(message)
	var b bytes.Buffer
	b.WriteString("SSHSIG")
	sshString(&b, []byte(namespace))
	sshString(&b, nil) // reserved
	sshString(&b, []byte("sha512"))
	sshString(&b, sum[:])
	return b.Bytes()
}

// armor puts the signature (r, s) over signedData into the text block git stores in the commit.
func armor(pub *ecdsa.PublicKey, namespace string, r, s *big.Int) ([]byte, error) {
	blob, err := publicBlob(pub)
	if err != nil {
		return nil, err
	}
	var rs, sig, b bytes.Buffer
	sshMpint(&rs, r)
	sshMpint(&rs, s)
	sshString(&sig, []byte(sshKeyType))
	sshString(&sig, rs.Bytes())

	b.WriteString("SSHSIG")
	binary.Write(&b, binary.BigEndian, uint32(1)) // version
	sshString(&b, blob)
	sshString(&b, []byte(namespace))
	sshString(&b, nil) // reserved
	sshString(&b, []byte("sha512"))
	sshString(&b, sig.Bytes())

	text := base64.StdEncoding.EncodeToString(b.Bytes())
	var out bytes.Buffer
	out.WriteString("-----BEGIN SSH SIGNATURE-----\n")
	for len(text) > 70 {
		out.WriteString(text[:70] + "\n")
		text = text[70:]
	}
	out.WriteString(text + "\n-----END SSH SIGNATURE-----\n")
	return out.Bytes(), nil
}
