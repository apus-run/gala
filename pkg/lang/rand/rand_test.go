package rand_test

import (
	"strings"
	"testing"

	"github.com/apus-run/gala/pkg/lang/rand"
)

func TestRandomStrings(t *testing.T) {
	const defaultAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	for _, tc := range []struct {
		name     string
		generate func(int) string
		custom   func(int, string) string
	}{
		{"random", rand.RandomString, rand.RandomStringWithAlphabet},
		{"pseudorandom", rand.PseudorandomString, rand.PseudorandomStringWithAlphabet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, n := range []int{0, 1, 10, 256} {
				checkAlphabet(t, tc.generate(n), defaultAlphabet, n)
				for _, alphabet := range []string{"x", "0123456789_", "abcdef123", "!@#$%^&*()"} {
					checkAlphabet(t, tc.custom(n, alphabet), alphabet, n)
				}
			}
		})
	}
}

func checkAlphabet(t *testing.T, s, alphabet string, n int) {
	t.Helper()
	if len(s) != n {
		t.Fatalf("length %d, want %d", len(s), n)
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(alphabet, s[i]) < 0 {
			t.Fatalf("byte %q at %d outside %q", s[i], i, alphabet)
		}
	}
}
