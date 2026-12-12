package sqljson_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/pkg/sqljson"
)

func TestMap(t *testing.T) {
	var counts sqljson.Map[int64]
	value, err := counts.Value()
	require.NoError(t, err)
	require.Equal(t, "{}", value)
	data, err := json.Marshal(counts)
	require.NoError(t, err)
	require.Equal(t, "{}", string(data))
	require.NoError(t, counts.Scan(`{"old":1}`))
	counts["old"]++
	counts.Set("count", 4)
	require.EqualValues(t, 4, counts.Get("count"))
	before := counts
	require.Error(t, counts.Scan(nil))
	require.Error(t, counts.Scan(""))
	require.Error(t, counts.Scan(`{"old":3,"n":false}`))
	require.NoError(t, counts.Scan([]byte(`{"id":9007199254740993}`)))
	require.Equal(t, sqljson.Map[int64]{"old": 2, "count": 4}, before)
	require.Equal(t, sqljson.Map[int64]{"id": 9007199254740993}, counts)
	value, err = counts.Value()
	require.NoError(t, err)
	require.Equal(t, `{"id":9007199254740993}`, value)
}

func TestMapCodecs(t *testing.T) {
	m := sqljson.Map[sqljson.Array[int]]{"old": {1}}
	require.NoError(t, m.UnmarshalJSON([]byte(`{"new":[2]}`)))
	require.Equal(t, sqljson.Map[sqljson.Array[int]]{"new": {2}}, m)
	data, err := m.MarshalJSON()
	require.NoError(t, err)
	require.Equal(t, `{"new":[2]}`, string(data))

	require.NoError(t, json.Unmarshal([]byte(`{"a":null}`), &m))
	require.Equal(t, sqljson.Map[sqljson.Array[int]]{"a": nil}, m)
	data, err = json.Marshal(m)
	require.NoError(t, err)
	require.Equal(t, `{"a":[]}`, string(data))
}
