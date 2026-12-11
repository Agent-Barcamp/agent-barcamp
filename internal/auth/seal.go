package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Sealer encrypts and authenticates small secrets the server keeps: refresh
// tokens at rest and the sign-in state cookie. Each sealed value is bound to
// a purpose, so a value sealed for one purpose does not open for another.
type Sealer struct {
	aead cipher.AEAD
}

// PurposeRefreshToken seals refresh tokens at rest.
const PurposeRefreshToken = "refresh-token"

// SealerKeyLen is the key length: AES-256.
const SealerKeyLen = 32

// ParseSealerKey decodes a base64 (standard or URL alphabet, padded or not)
// key of SealerKeyLen bytes.
func ParseSealerKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			if len(b) != SealerKeyLen {
				return nil, fmt.Errorf("key has %d bytes, want %d", len(b), SealerKeyLen)
			}
			return b, nil
		}
	}
	return nil, errors.New("key is not base64")
}

// NewSealer returns a sealer with a key of SealerKeyLen bytes.
func NewSealer(key []byte) (*Sealer, error) {
	if len(key) != SealerKeyLen {
		return nil, fmt.Errorf("key has %d bytes, want %d", len(key), SealerKeyLen)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{aead: aead}, nil
}

// Seal encrypts plain for a purpose and returns it base64url-encoded.
func (s *Sealer) Seal(plain []byte, purpose string) string {
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce) // never fails, see crypto/rand
	return base64.RawURLEncoding.EncodeToString(s.aead.Seal(nonce, nonce, plain, []byte(purpose)))
}

// ErrSealed means a sealed value is malformed, tampered with, or was sealed
// with another key or for another purpose.
var ErrSealed = errors.New("sealed value does not open")

// Open decrypts a value sealed for a purpose.
func (s *Sealer) Open(sealed, purpose string) ([]byte, error) {
	b, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil || len(b) < s.aead.NonceSize() {
		return nil, ErrSealed
	}
	n := s.aead.NonceSize()
	plain, err := s.aead.Open(nil, b[:n], b[n:], []byte(purpose))
	if err != nil {
		return nil, ErrSealed
	}
	return plain, nil
}
