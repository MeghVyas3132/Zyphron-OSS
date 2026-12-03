// Package secret seals credentials at rest (GitHub App key, webhook secret, env
// secrets) with AES-256-GCM under a master key file only the server can read.
package secret

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const version = 1

// Box seals and opens with one master key.
type Box struct {
	aead cipher.AEAD
	id   []byte // first 8 bytes of SHA-256(key): names the key in sealed data
}

// Generate writes a new random master key to path (mode 0600) unless one is
// there already, and reports whether it created one. An existing key is never
// replaced: every sealed secret depends on it.
func Generate(path string) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return false, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := f.WriteString(hex.EncodeToString(key) + "\n"); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return false, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return false, err
	}
	return true, f.Close()
}

// Load reads the master key; the file must not be readable by group or others.
func Load(path string) (*Box, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("master key: %w", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("master key %s is mode %#o; it must be 0600", path, st.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(string(bytes.TrimSpace(raw)))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("master key %s: want 64 hex characters", path)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(key)
	return &Box{aead: aead, id: sum[:8]}, nil
}

// Seal returns version | key id | nonce | ciphertext, with the key id as
// additional data.
func (b *Box) Seal(plain []byte) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte{version}, b.id...)
	out = append(out, nonce...)
	return b.aead.Seal(out, nonce, plain, b.id), nil
}

// Open reverses Seal.
func (b *Box) Open(sealed []byte) ([]byte, error) {
	head := 1 + len(b.id) + b.aead.NonceSize()
	if len(sealed) < head+b.aead.Overhead() || sealed[0] != version {
		return nil, errors.New("sealed secret: malformed or unknown version")
	}
	id := sealed[1 : 1+len(b.id)]
	if !bytes.Equal(id, b.id) {
		return nil, fmt.Errorf("sealed secret was made with a different key (%x, this key is %x)", id, b.id)
	}
	nonce := sealed[1+len(b.id) : head]
	plain, err := b.aead.Open(nil, nonce, sealed[head:], b.id)
	if err != nil {
		return nil, errors.New("sealed secret: authentication failed (tampered or corrupted)")
	}
	return plain, nil
}
