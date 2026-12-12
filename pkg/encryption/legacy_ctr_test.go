package encryption

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An object encrypted before the authenticated stream, an IV and AES-CTR
// ciphertext, is read back whatever its metadata says of it.
func TestAnObjectEncryptedWithCTRIsReadBack(t *testing.T) {
	key := make([]byte, 32)
	iv := make([]byte, aes.BlockSize)
	_, _ = rand.Read(key)
	_, _ = rand.Read(iv)
	plain := bytes.Repeat([]byte("legacy object "), 1000)
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	sealed := make([]byte, len(plain))
	cipher.NewCTR(block, iv).XORKeyStream(sealed, plain)
	stored := append(bytes.Clone(iv), sealed...)

	e := &aesGCMEncryptor{}
	for _, meta := range []*EncryptionMetadata{nil, {}, {Algorithm: "AES-256-CTR"}} {
		var out bytes.Buffer
		require.NoError(t, e.DecryptStream(bytes.NewReader(stored), &out, key, meta))
		assert.Equal(t, plain, out.Bytes())
	}
	assert.Error(t, e.DecryptStream(bytes.NewReader(iv[:5]), &bytes.Buffer{}, key, nil), "an IV cut short")
}
