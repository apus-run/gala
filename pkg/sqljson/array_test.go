package sqljson_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/pkg/sqljson"
)

func TestArray(t *testing.T) {
	var steps sqljson.Array[string]
	value, err := steps.Value()
	require.NoError(t, err)
	require.Equal(t, "[]", value)
	data, err := json.Marshal(steps)
	require.NoError(t, err)
	require.Equal(t, "[]", string(data))
	steps = append(steps, "review", "approve")
	require.Equal(t, "review", steps[0])
	value, err = steps.Value()
	require.NoError(t, err)
	require.Equal(t, `["review","approve"]`, value)

	before := steps
	require.Error(t, steps.Scan(`["ship",7]`))
	require.Error(t, steps.Scan(nil))
	require.Error(t, steps.Scan(""))
	require.NoError(t, steps.Scan([]byte(`["ship"]`)))
	require.Equal(t, sqljson.Array[string]{"ship"}, steps)
	require.Equal(t, sqljson.Array[string]{"review", "approve"}, before)
	require.NoError(t, steps.Scan("[]"))
	require.NotNil(t, steps)
	require.Empty(t, steps)
}

func TestArrayBytesAreNumbers(t *testing.T) {
	var values sqljson.Array[byte]
	require.NoError(t, values.Scan("[0,255]"))
	require.Error(t, values.Scan("[1,256]"))
	require.Equal(t, sqljson.Array[byte]{0, 255}, values)
	value, err := values.Value()
	require.NoError(t, err)
	require.Equal(t, "[0,255]", value)
	data, err := json.Marshal(values)
	require.NoError(t, err)
	require.Equal(t, "[0,255]", string(data))
	require.NoError(t, json.Unmarshal(data, &values))
	require.Equal(t, sqljson.Array[byte]{0, 255}, values)
	require.NoError(t, json.Unmarshal([]byte("null"), &values))
	require.Nil(t, values)
	data, err = json.Marshal(values)
	require.NoError(t, err)
	require.Equal(t, "[]", string(data))
}

func TestArrayNamedByteStates(t *testing.T) {
	type state uint8
	states := sqljson.Array[state]{0, 1, 2, 255}
	const want = "[0,1,2,255]"
	value, err := states.Value()
	require.NoError(t, err)
	require.Equal(t, want, value)
	data, err := json.Marshal(states)
	require.NoError(t, err)
	require.Equal(t, want, string(data))
	var got sqljson.Array[state]
	require.NoError(t, got.UnmarshalJSON(data))
	require.Equal(t, states, got)
	encoded, err := got.MarshalJSON()
	require.NoError(t, err)
	require.Equal(t, data, encoded)
	require.Error(t, json.Unmarshal([]byte(`"AAEC/w=="`), &got))
	require.Error(t, json.Unmarshal([]byte("[1,256]"), &got))
	require.Equal(t, states, got)
}

func TestArrayScanLegacyBase64(t *testing.T) {
	var data sqljson.Array[byte]
	require.NoError(t, data.Scan(`"AQI="`))
	require.Equal(t, sqljson.Array[byte]{1, 2}, data)
	var colErr *sqljson.Error
	require.ErrorAs(t, data.Scan(`"bad!!"`), &colErr)
	require.Equal(t, "decode", colErr.Op)
	require.Equal(t, sqljson.Array[byte]{1, 2}, data)
	require.Error(t, data.UnmarshalJSON([]byte(`"AQI="`)))
	value, err := data.Value()
	require.NoError(t, err)
	require.Equal(t, "[1,2]", value)

	type state uint8
	var states sqljson.Array[state]
	require.NoError(t, states.Scan([]byte(`"AP8="`)))
	require.Equal(t, sqljson.Array[state]{0, 255}, states)
}

func TestArrayCodecOptions(t *testing.T) {
	rows := sqljson.Array[preferences]{{Theme: "dark"}}
	err := json.Unmarshal([]byte(`[{"theme":"new","unknown":1}]`), &rows, json.RejectUnknownMembers(true))
	require.ErrorIs(t, err, json.ErrUnknownName)
	require.Equal(t, "dark", rows[0].Theme)
	data, err := json.Marshal(sqljson.Array[int]{123}, json.StringifyNumbers(true))
	require.NoError(t, err)
	require.Equal(t, `["123"]`, string(data))
}
