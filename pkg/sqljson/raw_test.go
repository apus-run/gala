package sqljson_test

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/pkg/sqljson"
)

func TestRaw(t *testing.T) {
	const doc = `{ "id":9007199254740993, "name":"customer" }`
	buf := []byte(doc)
	raw, err := sqljson.ParseRaw(buf)
	require.NoError(t, err)
	clear(buf)
	require.Equal(t, doc, raw.String())
	require.Equal(t, fmt.Sprintf("sqljson.Raw(%d bytes)", len(doc)), fmt.Sprintf("%#v", raw))
	value, err := raw.Value()
	require.NoError(t, err)
	require.Equal(t, doc, value)

	previous := raw
	buf = []byte("[1,2]")
	require.NoError(t, raw.Scan(buf))
	clear(buf)
	require.Equal(t, "[1,2]", raw.String())
	require.Equal(t, doc, previous.String())
	data, err := json.Marshal(raw)
	require.NoError(t, err)
	require.Equal(t, "[1,2]", string(data))
	require.NoError(t, json.Unmarshal([]byte("true"), &raw))
	require.Equal(t, "true", raw.String())
}

func TestRawInvalidDocument(t *testing.T) {
	raw, err := sqljson.ParseRaw(`{"ok":true}`)
	require.NoError(t, err)
	for _, bad := range []string{"", " ", "not JSON", "1 2", `{"a":1,"a":2}`, `{"bad":`} {
		_, err = sqljson.ParseRaw(bad)
		require.Error(t, err)
		require.Error(t, raw.Scan(bad))
		require.Equal(t, `{"ok":true}`, raw.String())
	}
	raw[0] = '!'
	value, err := raw.Value()
	require.Error(t, err)
	require.Nil(t, value)
	_, err = json.Marshal(raw)
	require.Error(t, err)
	require.Error(t, (*sqljson.Raw)(nil).UnmarshalJSON([]byte("null")))
}

func TestRawNull(t *testing.T) {
	var raw sqljson.Raw
	value, err := raw.Value()
	require.NoError(t, err)
	require.Equal(t, "null", value)
	require.NoError(t, raw.Scan("null"))
	require.Error(t, raw.Scan(nil))
	require.Equal(t, "null", raw.String())
}

func FuzzRawScan(f *testing.F) {
	for _, seed := range []string{"", "null", "1 2", `{"x":1,"x":2}`, `{"id":9007199254740993,"items":[null,"茶"]}`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		const previous = `{"state":"pending"}`
		raw := sqljson.Raw(previous)
		buffer := bytes.Clone(input)
		err := raw.Scan(buffer)
		if !jsontext.Value(input).IsValid() {
			require.Error(t, err)
			require.Equal(t, previous, raw.String())
			return
		}
		require.NoError(t, err)
		clear(buffer)
		stored, err := raw.Value()
		require.NoError(t, err)
		require.Equal(t, string(input), stored)
	})
}
