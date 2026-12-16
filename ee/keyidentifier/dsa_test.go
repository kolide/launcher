package keyidentifier

import (
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	dsaPubKeyFixture  = "qSvQOQgKywn6lWe5.pub"
	rsaPubKeyFixture  = "04r7Ibo49vsZ6QUB.pub"
	dsaPrivKeyFixture = "TPUmfdtjQD3QCfOD"
)

// readPubKeyBlob returns the SSH wire-format key from an authorized_keys-style .pub fixture.
func readPubKeyBlob(t *testing.T, name string) []byte {
	data, err := os.ReadFile(filepath.Join("testdata", "specs", name))
	require.NoError(t, err)
	fields := strings.Fields(string(data))
	require.GreaterOrEqual(t, len(fields), 2, "malformed public key fixture")
	blob, err := base64.StdEncoding.DecodeString(fields[1])
	require.NoError(t, err)
	return blob
}

func TestIsDSAPublicKey(t *testing.T) {
	t.Parallel()

	dsaBlob := readPubKeyBlob(t, dsaPubKeyFixture)

	for _, tt := range []struct {
		name     string
		blob     []byte
		expected bool
	}{
		{name: "dsa", blob: dsaBlob, expected: true},
		{name: "rsa", blob: readPubKeyBlob(t, rsaPubKeyFixture), expected: false},
		{name: "truncated", blob: dsaBlob[:len(dsaBlob)-1], expected: false},
		{name: "trailing data", blob: append(append([]byte{}, dsaBlob...), 0), expected: false},
		{name: "empty", blob: nil, expected: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.expected, isDSAPublicKey(tt.blob))
		})
	}
}

func TestDSAPrivateKeyBits(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile(filepath.Join("testdata", "specs", dsaPrivKeyFixture))
	require.NoError(t, err)
	block, _ := pem.Decode(data)
	require.NotNil(t, block)

	for _, tt := range []struct {
		name         string
		der          []byte
		expectedBits int
		expectErr    bool
	}{
		{name: "valid", der: block.Bytes, expectedBits: 1024},
		{name: "trailing data", der: append(append([]byte{}, block.Bytes...), 0), expectErr: true},
		{name: "garbage", der: []byte("not a key"), expectErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bits, err := dsaPrivateKeyBits(tt.der)
			if tt.expectErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expectedBits, bits)
		})
	}
}

// Expected fingerprints are from the fixtures' .json specs, as reported by ssh-keygen.
func TestFingerprints(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name           string
		fixture        string
		expectedSHA256 string
		expectedMD5    string
	}{
		{
			name:           "dsa",
			fixture:        dsaPubKeyFixture,
			expectedSHA256: "5+KQr38ZtQpZF89jazXW4X1Zxl3j8LWZ2UJLx2w4ogg",
			expectedMD5:    "7c:22:85:56:5b:5b:95:7f:6b:31:d6:2e:c6:41:9b:9c",
		},
		{
			name:           "rsa",
			fixture:        rsaPubKeyFixture,
			expectedSHA256: "nOILjoqwDDyboGsiHXBjgG7/hsSiNU1+w5TStsfht54",
			expectedMD5:    "62:96:83:39:44:39:25:d8:e7:c7:67:5b:ee:82:cd:df",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			blob := readPubKeyBlob(t, tt.fixture)
			require.Equal(t, tt.expectedSHA256, fingerprintSHA256(blob))
			require.Equal(t, tt.expectedMD5, fingerprintMD5(blob))
		})
	}
}
