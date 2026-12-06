// Package crypt encrypts strings with AES-256-GCM and supports key rotation.
package crypt

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
)

var (
	ciphertextEncoding   = base64.StdEncoding.Strict()
	errInvalidCiphertext = errors.New("crypt: invalid ciphertext")
)

// Encrypter writes with its current key and reads with any configured key.
// Construct it with [New]. Its methods are safe for concurrent use.
type Encrypter struct {
	ciphers []cipher.AEAD // current key first, followed by previous keys
}

// New constructs an Encrypter from raw 32-byte AES keys. To rotate, pass the
// new key as currentKey and keep any keys needed to read older ciphertexts in
// previousKeys. The caller may reuse the key slices after New returns.
func New(currentKey []byte, previousKeys ...[]byte) (*Encrypter, error) {
	keys := append([][]byte{currentKey}, previousKeys...)
	ciphers := make([]cipher.AEAD, len(keys))
	for i, key := range keys {
		if len(key) != 32 {
			return nil, fmt.Errorf("crypt: key %d is %d bytes, want 32", i+1, len(key))
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		ciphers[i], err = cipher.NewGCMWithRandomNonce(block)
		if err != nil {
			return nil, err
		}
	}
	return &Encrypter{ciphers: ciphers}, nil
}

// EncryptString returns the random nonce, ciphertext and authentication tag
// encoded together in standard padded Base64. A key may encrypt at most 2^32
// messages across all instances using it.
func (e *Encrypter) EncryptString(plaintext string) string {
	sealed := e.ciphers[0].Seal(nil, nil, []byte(plaintext), nil)
	return ciphertextEncoding.EncodeToString(sealed)
}

// DecryptString authenticates and decrypts ciphertext. usedPreviousKey is
// true only if a previous key decrypted it. EncryptString can then re-encrypt
// the plaintext with the current key. On failure it returns "", false and an error.
func (e *Encrypter) DecryptString(ciphertext string) (plaintext string, usedPreviousKey bool, err error) {
	sealed, err := ciphertextEncoding.DecodeString(ciphertext)
	// Go's strict Base64 decoder still skips CR and LF. Check the encoded
	// length so that only the original, unwrapped representation is accepted.
	if err != nil || len(ciphertext) != ciphertextEncoding.EncodedLen(len(sealed)) {
		return "", false, errInvalidCiphertext
	}
	for i, aead := range e.ciphers {
		plain, err := aead.Open(nil, nil, sealed, nil)
		if err == nil {
			return string(plain), i > 0, nil
		}
	}
	return "", false, errInvalidCiphertext
}
