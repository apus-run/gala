package optional_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/pkg/optional"
)

func TestPatchFieldUnmarshalJSON(t *testing.T) {
	empty := ""
	for _, tt := range []struct {
		name          string
		input         string
		wantValue     *string
		wantPresent   bool
		wantTypeError bool
	}{
		{name: "omitted", input: `{}`},
		{name: "null", input: `{"note":null}`, wantPresent: true},
		{name: "empty string", input: `{"note":""}`, wantValue: &empty, wantPresent: true},
		{name: "number", input: `{"note":42}`, wantTypeError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var patch struct {
				Note optional.PatchField[*string] `json:"note"`
			}
			err := json.Unmarshal([]byte(tt.input), &patch)
			if tt.wantTypeError {
				var typeErr *json.SemanticError
				require.ErrorAs(t, err, &typeErr)
				return
			}
			require.NoError(t, err)
			value, present := patch.Note.Get()
			require.Equal(t, tt.wantValue, value)
			require.Equal(t, tt.wantPresent, present)
		})
	}
}

func TestPatchFieldJSONRoundTrip(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input string
	}{
		{name: "omitted", input: `{}`},
		{name: "null", input: `{"note":null}`},
		{name: "empty string", input: `{"note":""}`},
		{name: "nonempty string", input: `{"note":"hello"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var patch struct {
				Note optional.PatchField[*string] `json:"note,omitzero"`
			}
			require.NoError(t, json.Unmarshal([]byte(tt.input), &patch))
			got, err := json.Marshal(patch)
			require.NoError(t, err)
			require.Equal(t, tt.input, string(got))
		})
	}
}

func TestStreamingOptions(t *testing.T) {
	v := optional.New(42)
	require.Error(t, json.Unmarshal([]byte("nul"), &v))
	require.Equal(t, optional.New(42), v)
	var f optional.PatchField[optional.Value[[]int]]
	data, err := json.Marshal(f)
	require.NoError(t, err)
	require.JSONEq(t, "null", string(data))
	require.NoError(t, json.Unmarshal([]byte("[1]"), &f))
	require.Error(t, json.Unmarshal([]byte("[false]"), &f))
	got, present := f.Get()
	require.True(t, present)
	require.Equal(t, optional.New([]int{1}), got)
	data, err = json.Marshal(optional.New([]int(nil)), json.FormatNilSliceAsNull(true))
	require.NoError(t, err)
	require.Equal(t, "null", string(data))
}

func TestPatchFieldDocument(t *testing.T) {
	var f optional.PatchField[int]
	raw, err := f.MarshalJSON()
	require.NoError(t, err)
	require.Equal(t, "null", string(raw))

	require.NoError(t, f.UnmarshalJSON([]byte("7")))
	v, present := f.Get()
	require.True(t, present)
	require.Equal(t, 7, v)

	raw, err = f.MarshalJSON()
	require.NoError(t, err)
	require.Equal(t, "7", string(raw))

	// Trailing garbage must fail without mutating the receiver.
	require.Error(t, f.UnmarshalJSON([]byte("8 true")))
	v, present = f.Get()
	require.True(t, present)
	require.Equal(t, 7, v)
}
