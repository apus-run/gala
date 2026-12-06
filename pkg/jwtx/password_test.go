package jwtx_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/apus-run/gala/pkg/jwtx"
)

func TestNeedsRehash(t *testing.T) {
	const password = "test-password"

	current, err := jwtx.Encrypt(password)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(current, "$2a$"), "expected Encrypt to produce a $2a$ hash")
	cost, err := bcrypt.Cost([]byte(current))
	require.NoError(t, err)
	require.Equal(t, bcrypt.DefaultCost, cost)

	lower, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost-1)
	require.NoError(t, err)
	higher, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost+1)
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		hash    string
		want    bool
		wantErr bool
	}{
		{name: "below default", hash: string(lower), want: true},
		{name: "default from Encrypt", hash: current},
		{name: "above default", hash: string(higher)},
		{name: "too short", hash: "invalid", wantErr: true},
		{name: "nonnumeric cost", hash: "$2a$xx$" + strings.Repeat(".", 22+31), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := jwtx.NeedsRehash(tc.hash)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, got)
		})
	}
}
