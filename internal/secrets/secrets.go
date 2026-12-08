package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
)

// Box encrypts secrets at rest using an application key supplied by the
// deployment secret manager. Ciphertexts include a random GCM nonce prefix.
type Box struct{ aead cipher.AEAD }

// GenerateSIPPassword returns a 256-bit random hexadecimal password. Hex was
// chosen to avoid escaping edge cases in common SIP clients and UIs.
func GenerateSIPPassword() (string, error) {
	var raw [32]byte
	if _, err := io.ReadFull(rand.Reader, raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func New(key []byte) (*Box, error) {
	if len(key) == 0 {
		return nil, nil
	}
	if len(key) != 32 {
		return nil, errors.New("secret encryption key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

func (b *Box) Seal(plaintext []byte) ([]byte, error) {
	if b == nil || b.aead == nil {
		return nil, errors.New("secret encryption is not configured")
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return b.aead.Seal(nonce, nonce, plaintext, nil), nil
}

func (b *Box) Open(ciphertext []byte) ([]byte, error) {
	if b == nil || b.aead == nil {
		return nil, errors.New("secret encryption is not configured")
	}
	nonceSize := b.aead.NonceSize()
	if len(ciphertext) < nonceSize {
		return nil, errors.New("invalid encrypted secret")
	}
	nonce, data := ciphertext[:nonceSize], ciphertext[nonceSize:]
	return b.aead.Open(nil, nonce, data, nil)
}
