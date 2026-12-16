package keyidentifier

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"golang.org/x/crypto/ssh"
)

const keyAlgoDSA = "ssh-dss"

// isDSAPublicKey reports whether blob is an SSH wire-format DSA public key (RFC 4253 section 6.6).
// x/crypto/ssh no longer supports DSA, so we parse DSA keys ourselves.
func isDSAPublicKey(blob []byte) bool {
	var w struct {
		Type       string
		P, Q, G, Y *big.Int
		Rest       []byte `ssh:"rest"`
	}
	if ssh.Unmarshal(blob, &w) != nil {
		return false
	}
	return w.Type == keyAlgoDSA && len(w.Rest) == 0
}

// dsaPrivateKeyBits returns the key size of a PEM "DSA PRIVATE KEY" block's DER contents.
func dsaPrivateKeyBits(der []byte) (int, error) {
	var k struct {
		Version       int
		P, Q, G, Y, X *big.Int
	}
	rest, err := asn1.Unmarshal(der, &k)
	if err != nil {
		return 0, fmt.Errorf("unmarshalling DER: %w", err)
	}
	if len(rest) > 0 {
		return 0, errors.New("trailing data after DSA private key")
	}
	return len(k.Y.Bytes()) * 8, nil
}

// fingerprintSHA256 matches ssh.FingerprintSHA256, without the "SHA256:" prefix.
func fingerprintSHA256(blob []byte) string {
	sum := sha256.Sum256(blob)
	return base64.RawStdEncoding.EncodeToString(sum[:])
}

// fingerprintMD5 matches ssh.FingerprintLegacyMD5.
func fingerprintMD5(blob []byte) string {
	sum := md5.Sum(blob)
	hexarray := make([]string, len(sum))
	for i, c := range sum {
		hexarray[i] = hex.EncodeToString([]byte{c})
	}
	return strings.Join(hexarray, ":")
}
