// Package secrets seals small values (provider passwords) at rest with AES-GCM
// under a random key kept in a file in the data folder.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const keySize = 32 // AES-256

// Box seals and opens byte strings. It is safe for concurrent use.
type Box struct {
	aead cipher.AEAD
}

// OpenBox loads the key from keyPath. When the file does not exist it creates
// it with a random 32-byte key and mode 0600. An existing file that is not
// exactly 32 bytes is an error and is left untouched: replacing it would make
// everything already sealed unreadable.
func OpenBox(keyPath string) (*Box, error) {
	key, err := os.ReadFile(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		key, err = createKey(keyPath)
	}
	if err != nil {
		return nil, fmt.Errorf("secrets: key file: %w", err)
	}
	if len(key) != keySize {
		return nil, fmt.Errorf("secrets: key file %s is %d bytes, want %d", keyPath, len(key), keySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("secrets: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("secrets: %w", err)
	}
	return &Box{aead: aead}, nil
}

// createKey writes a new random key. O_EXCL makes a concurrent creator lose
// cleanly (it then reads the winner's file) instead of overwriting it.
func createKey(path string) ([]byte, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	key := make([]byte, keySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return nil, err
	}
	return key, nil
}

// Seal encrypts plain. The result is the random nonce followed by the
// ciphertext and its authentication tag, so every call gives different bytes.
func (b *Box) Seal(plain []byte) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize(), b.aead.NonceSize()+len(plain)+b.aead.Overhead())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("secrets: nonce: %w", err)
	}
	return b.aead.Seal(nonce, nonce, plain, nil), nil
}

// Open reverses Seal. It fails if the bytes were altered or were sealed under
// a different key.
func (b *Box) Open(sealed []byte) ([]byte, error) {
	ns := b.aead.NonceSize()
	if len(sealed) < ns+b.aead.Overhead() {
		return nil, errors.New("secrets: sealed value is too short")
	}
	plain, err := b.aead.Open(nil, sealed[:ns], sealed[ns:], nil)
	if err != nil {
		return nil, errors.New("secrets: cannot open sealed value (wrong key or altered data)")
	}
	return plain, nil
}
