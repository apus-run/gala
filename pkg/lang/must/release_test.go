//go:build release

package must

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReleaseShouldErr(t *testing.T) {
	first := errors.New("first")
	require.ErrorIs(t, ShouldErr(nil, first, errors.New("second")), first)
	Should(first)
}
