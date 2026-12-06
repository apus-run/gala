package crypt_test

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"testing"

	"github.com/apus-run/gala/pkg/crypt"
)

func mustNew(t *testing.T, current []byte, previous ...[]byte) *crypt.Encrypter {
	t.Helper()
	e, err := crypt.New(current, previous...)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func requireRejected(t *testing.T, e *crypt.Encrypter, ciphertext string) {
	t.Helper()
	got, previous, err := e.DecryptString(ciphertext)
	if err == nil || got != "" || previous {
		t.Fatalf("DecryptString = (%q, %t, %v), want empty plaintext, false and an error", got, previous, err)
	}
}

func TestKeyRotation(t *testing.T) {
	current := bytes.Repeat([]byte{1}, 32)
	previous := bytes.Repeat([]byte{2}, 32)
	oldest := bytes.Repeat([]byte{3}, 32)
	rotated := mustNew(t, current, previous, oldest)
	currentOnly := mustNew(t, current)

	for _, tc := range []struct {
		name string
		key  []byte
	}{
		{"previous key", previous},
		{"oldest key", oldest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const token = "租户的 API token"
			oldOnly := mustNew(t, tc.key)
			original := oldOnly.EncryptString(token)
			plain, usedPrevious, err := rotated.DecryptString(original)
			if err != nil || plain != token || !usedPrevious {
				t.Fatalf("read before rewrite = (%q, %t, %v), want original token and old-key flag", plain, usedPrevious, err)
			}

			rewritten := rotated.EncryptString(plain)
			got, usedPrevious, err := currentOnly.DecryptString(rewritten)
			if err != nil || got != token || usedPrevious {
				t.Fatalf("read with current key only = (%q, %t, %v), want original token and current-key flag", got, usedPrevious, err)
			}
			got, usedPrevious, err = rotated.DecryptString(rewritten)
			if err != nil || got != token || usedPrevious {
				t.Fatalf("read after rewrite with old keys configured = (%q, %t, %v)", got, usedPrevious, err)
			}
			t.Run("retired key cannot read rewritten ciphertext", func(t *testing.T) {
				requireRejected(t, oldOnly, rewritten)
			})
			t.Run("retiring old keys makes original ciphertext unreadable", func(t *testing.T) {
				requireRejected(t, currentOnly, original)
			})
		})
	}
}

func TestDecryptStringPrefersCurrentKeyWhenRepeated(t *testing.T) {
	keyA := bytes.Repeat([]byte{'A'}, 32)
	keyB := bytes.Repeat([]byte{'B'}, 32)
	const want = "written with B"
	ciphertext := mustNew(t, keyB).EncryptString(want)
	reader := mustNew(t, keyB, keyA, bytes.Clone(keyB))

	got, usedPreviousKey, err := reader.DecryptString(ciphertext)
	if err != nil || got != want || usedPreviousKey {
		t.Fatalf("DecryptString = (%q, %t, %v), want (%q, false, nil)", got, usedPreviousKey, err, want)
	}
}

func TestDecryptStringRejectsTampering(t *testing.T) {
	oldKey := bytes.Repeat([]byte{7}, 32)
	e := mustNew(t, bytes.Repeat([]byte{8}, 32), oldKey)
	const secret = "credential"
	encoded := mustNew(t, oldKey).EncryptString(secret)
	if got, previous, err := e.DecryptString(encoded); err != nil || got != secret || !previous {
		t.Fatalf("unmodified ciphertext = (%q, %t, %v), want original credential and old-key flag", got, previous, err)
	}
	sealed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	const nonceSize, tagSize = 12, 16
	if len(sealed) != nonceSize+len(secret)+tagSize {
		t.Fatalf("unexpected AES-GCM payload length %d", len(sealed))
	}
	for _, tc := range []struct {
		name  string
		index int
	}{
		{"nonce", 0},
		{"ciphertext", nonceSize},
		{"authentication tag", len(sealed) - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := bytes.Clone(sealed)
			changed[tc.index] ^= 1
			requireRejected(t, e, base64.StdEncoding.EncodeToString(changed))
		})
	}
	t.Run("truncated tag", func(t *testing.T) {
		requireRejected(t, e, base64.StdEncoding.EncodeToString(sealed[:len(sealed)-1]))
	})
	t.Run("empty ciphertext", func(t *testing.T) {
		requireRejected(t, e, "")
	})
	t.Run("invalid base64", func(t *testing.T) {
		requireRejected(t, e, "!")
	})
	t.Run("wrapped base64", func(t *testing.T) {
		requireRejected(t, e, encoded+"\n")
	})
}

func TestDecryptStringRejectsNonzeroBase64PadBits(t *testing.T) {
	e := mustNew(t, bytes.Repeat([]byte{4}, 32))
	const want = "abc" // The sealed payload ends with one byte in its last Base64 group.
	canonical := e.EncryptString(want)
	if got, previous, err := e.DecryptString(canonical); err != nil || got != want || previous {
		t.Fatalf("canonical ciphertext decrypted to (%q, %t, %v), want (%q, false, nil)", got, previous, err, want)
	}
	sealed, err := base64.StdEncoding.Strict().DecodeString(canonical)
	if err != nil {
		t.Fatal(err)
	}

	changed := []byte(canonical)
	if !bytes.HasSuffix(changed, []byte("==")) {
		t.Fatal("test ciphertext needs two Base64 padding characters")
	}
	// Before "==" the last digit is A, Q, g or w. Its ASCII successor
	// sets the lowest unused bit of that digit.
	changed[len(changed)-3]++
	noncanonical := string(changed)
	decoded, err := base64.StdEncoding.DecodeString(noncanonical)
	if err != nil || !bytes.Equal(decoded, sealed) {
		t.Fatalf("permissive Base64 decoding must recover the original bytes, err = %v", err)
	}
	requireRejected(t, e, noncanonical)
}

func TestEncryptStringUsesAES256GCM(t *testing.T) {
	key := bytes.Repeat([]byte{9}, 32)
	e := mustNew(t, key)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		t.Fatal(err)
	}
	clear(key) // Both instances have consumed the caller's key.

	for _, tc := range []struct{ name, plaintext string }{
		{"empty", ""},
		{"arbitrary bytes", "\xff\x00\n密钥"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := e.EncryptString(tc.plaintext)
			if first == e.EncryptString(tc.plaintext) {
				t.Fatal("encrypting the same string twice returned identical ciphertexts")
			}
			sealed, err := base64.StdEncoding.DecodeString(first)
			if err != nil {
				t.Fatal(err)
			}
			plain, err := gcm.Open(nil, nil, sealed, nil)
			if err != nil || string(plain) != tc.plaintext {
				t.Fatalf("standard AES-256-GCM Open = (%q, %v), want %q", plain, err, tc.plaintext)
			}
			got, previous, err := e.DecryptString(first)
			if err != nil || got != tc.plaintext || previous {
				t.Fatalf("DecryptString = (%q, %t, %v), want %q and current-key flag", got, previous, err, tc.plaintext)
			}
		})
	}
}

func TestNewValidatesAllKeys(t *testing.T) {
	valid := make([]byte, 32)
	for _, tc := range []struct {
		name     string
		current  []byte
		previous [][]byte
	}{
		{"missing current", nil, nil},
		{"AES-128 current", make([]byte, 16), nil},
		{"AES-192 current", make([]byte, 24), nil},
		{"invalid previous after valid key", valid, [][]byte{valid, make([]byte, 16)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if e, err := crypt.New(tc.current, tc.previous...); err == nil || e != nil {
				t.Fatal("New accepted invalid keys")
			}
		})
	}
}
