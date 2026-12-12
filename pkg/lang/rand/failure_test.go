package rand_test

import (
	cryptorand "crypto/rand"
	"errors"
	"testing"
	"testing/iotest"

	"github.com/apus-run/gala/pkg/lang/rand"
	"github.com/stretchr/testify/require"
)

func TestRandomStringReaderFailure(t *testing.T) {
	// This test owns the package test binary's reader until cleanup. Do not run in parallel.
	original := cryptorand.Reader
	t.Cleanup(func() { cryptorand.Reader = original })
	err := errors.New("read failed")
	cryptorand.Reader = iotest.ErrReader(err)
	require.PanicsWithValue(t, err, func() { rand.RandomStringWithAlphabet(1, "ab") })
}
