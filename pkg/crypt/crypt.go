// Package crypt encrypts strings with AES-256-GCM and supports key rotation.
package crypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
)

var (
	ciphertextEncoding   = base64.StdEncoding.Strict()
	errInvalidCiphertext = errors.New("crypt: invalid ciphertext")
)

// Encrypter writes with its current key and reads with any configured key.
// Construct it with [New]. Its methods are safe for concurrent use.
type Encrypter struct {
	ciphers  []cipher.AEAD // current key first, followed by previous keys
	material *keyMaterial
}

// Keep the bytes behind a pointer even when fmt traverses an unexported
// Encrypter field and bypasses Format.
type keyMaterial struct{ prks [][]byte }

// Format redacts key material in diagnostic output, including Go syntax.
func (Encrypter) Format(s fmt.State, _ rune) { io.WriteString(s, "[redacted encrypter]") }

// New constructs an Encrypter from raw 32-byte AES keys. To rotate, pass the
// new key as currentKey and keep any keys needed to read older ciphertexts in
// previousKeys. The caller may reuse the key slices after New returns.
func New(currentKey []byte, previousKeys ...[]byte) (*Encrypter, error) {
	keys := append([][]byte{currentKey}, previousKeys...)
	return newEncrypter(keys, aes.NewCipher)
}

func newEncrypter(keys [][]byte, newBlock func([]byte) (cipher.Block, error)) (*Encrypter, error) {
	ciphers := make([]cipher.AEAD, len(keys))
	material := &keyMaterial{prks: make([][]byte, len(keys))}
	for i, key := range keys {
		prk, err := extractKey(key, i+1)
		if err != nil {
			return nil, err
		}
		material.prks[i] = prk
		block, err := newBlock(key)
		if err != nil {
			return nil, err
		}
		ciphers[i], err = cipher.NewGCMWithRandomNonce(block)
		if err != nil {
			return nil, err
		}
	}
	return &Encrypter{ciphers: ciphers, material: material}, nil
}

func extractKey(key []byte, position int) ([]byte, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("crypt: key %d is %d bytes, want 32", position, len(key))
	}
	return hkdf.Extract(sha256.New, key, nil)
}

func expandKey(prk []byte, scope string) ([]byte, error) {
	if strings.TrimSpace(scope) == "" {
		return nil, errors.New("crypt: empty scope")
	}
	return hkdf.Expand(sha256.New, prk, "gala/crypt/v1:"+scope, 32)
}

// Derive derives an independent AES-256 key for each key in the rotation,
// preserving its position. Nonblank scopes are used byte for byte.
func (e *Encrypter) Derive(scope string) (*Encrypter, error) {
	keys := make([][]byte, len(e.material.prks))
	for i, prk := range e.material.prks {
		key, err := expandKey(prk, scope)
		if err != nil {
			return nil, err
		}
		defer clear(key)
		keys[i] = key
	}
	return New(keys[0], keys[1:]...)
}

// EncryptString returns the random nonce, ciphertext and authentication tag
// encoded together in standard padded Base64. A key may encrypt at most 2^32
// messages across all instances using it.
func (e *Encrypter) EncryptString(plaintext string) string {
	return e.EncryptStringWithAAD(plaintext, nil)
}

// EncryptStringWithAAD binds plaintext to authenticated context supplied
// separately by the caller. The AAD is not included in the ciphertext.
func (e *Encrypter) EncryptStringWithAAD(plaintext string, aad []byte) string {
	sealed := e.ciphers[0].Seal(nil, nil, []byte(plaintext), aad)
	return ciphertextEncoding.EncodeToString(sealed)
}

// DecryptString authenticates and decrypts ciphertext. usedPreviousKey is
// true only if a previous key decrypted it. EncryptString can then re-encrypt
// the plaintext with the current key. On failure it returns "", false and an error.
func (e *Encrypter) DecryptString(ciphertext string) (plaintext string, usedPreviousKey bool, err error) {
	return e.DecryptStringWithAAD(ciphertext, nil)
}

// DecryptStringWithAAD requires the original authenticated context. Nil and
// empty AAD are equivalent. Failure never falls back to unbound decryption.
func (e *Encrypter) DecryptStringWithAAD(ciphertext string, aad []byte) (plaintext string, usedPreviousKey bool, err error) {
	sealed, err := ciphertextEncoding.DecodeString(ciphertext)
	// Go's strict Base64 decoder still skips CR and LF. Check the encoded
	// length so that only the original, unwrapped representation is accepted.
	if err != nil || len(ciphertext) != ciphertextEncoding.EncodedLen(len(sealed)) {
		return "", false, errInvalidCiphertext
	}
	for i, aead := range e.ciphers {
		plain, err := aead.Open(nil, nil, sealed, aad)
		if err == nil {
			return string(plain), i > 0, nil
		}
	}
	return "", false, errInvalidCiphertext
}
