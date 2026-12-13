// Package secret encrypts small secrets (Google refresh tokens) for storage.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
)

// version is the first byte of every ciphertext, so the format or key can
// change later without guessing.
const version byte = 1

// Box encrypts and decrypts with AES-256-GCM.
type Box struct {
	aead cipher.AEAD
}

// NewBox returns a Box for a 32-byte key.
func NewBox(key []byte) (*Box, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("secret: key must be 32 bytes, got %d", len(key))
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

// Seal encrypts plaintext. associated is bound to the ciphertext (for example
// the row's Google account ID), so a ciphertext copied to another row fails
// to open.
func (b *Box) Seal(plaintext, associated []byte) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, 1+len(nonce)+len(plaintext)+b.aead.Overhead())
	out = append(out, version)
	out = append(out, nonce...)
	return b.aead.Seal(out, nonce, plaintext, associated), nil
}

// Open decrypts a ciphertext made by Seal with the same associated data.
func (b *Box) Open(ciphertext, associated []byte) ([]byte, error) {
	ns := b.aead.NonceSize()
	if len(ciphertext) < 1+ns+b.aead.Overhead() {
		return nil, errors.New("secret: ciphertext too short")
	}
	if ciphertext[0] != version {
		return nil, fmt.Errorf("secret: unknown version %d", ciphertext[0])
	}
	nonce := ciphertext[1 : 1+ns]
	plain, err := b.aead.Open(nil, nonce, ciphertext[1+ns:], associated)
	if err != nil {
		return nil, errors.New("secret: decryption failed")
	}
	return plain, nil
}
