package script

import (
	"crypto/fips140"
	"errors"
	"os"
	"os/exec"
	"testing"
	"testing/fstest"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/components/rdb"
)

func TestStrictFIPS(t *testing.T) {
	// Strict enforcement is selected at process startup. Run just this test
	// in a fresh process and let go test collect its coverage too.
	const strict = "fips140=only"
	if !fips140.Enforced() && os.Getenv("GODEBUG") != strict {
		args := []string{"-test.run=^" + t.Name() + "$"}
		if dir := os.Getenv("GOCOVERDIR"); testing.CoverMode() != "" && dir != "" {
			args = append(args, "-test.gocoverdir="+dir)
		}
		cmd := exec.CommandContext(t.Context(), os.Args[0], args...)
		cmd.Env = append(os.Environ(), "GODEBUG="+strict)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}
	require.True(t, fips140.Enforced())
	const name, src = "one.lua", "return 1"
	_, err := LoadMap(map[string]string{name: src})
	require.ErrorIs(t, err, errors.ErrUnsupported)
	files := fstest.MapFS{name: {Data: []byte(src)}}
	_, err = LoadFS(files, name)
	require.ErrorIs(t, err, errors.ErrUnsupported)
	// Sending source via EVAL does not require a local digest.
	raw, err := ReadFS(files, name)
	require.NoError(t, err)
	require.Equal(t, src, raw[name])

	// Model a previously loaded snapshot without disabling strict mode.
	const digest = "e0e1f9fabfc9d4800c877a703b823ac0578ff8db" // Redis SHA-1 of src.
	const size = int64(len(src))
	s := &Set{
		limits: Limits{MaxScripts: 1, MaxScriptBytes: size, MaxTotalBytes: size},
		items:  map[string]*entry{name: {source: src, hash: digest}},
	}
	sc, ok := s.Lookup(name)
	require.False(t, ok)
	require.Nil(t, sc)
	_, err = s.Override(s)
	require.ErrorIs(t, err, errors.ErrUnsupported)
	c := redis.NewClient(&rdb.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { require.NoError(t, rdb.Close(c)) })
	require.ErrorIs(t, s.Preload(t.Context(), c, s.Names()), errors.ErrUnsupported)
	require.Equal(t, []bool{false}, c.ScriptExists(t.Context(), digest).Val())
}
