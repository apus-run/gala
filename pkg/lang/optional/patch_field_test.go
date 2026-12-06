package opt_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	opt "github.com/apus-run/gala/pkg/lang/optional"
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
				Note opt.PatchField[*string] `json:"note"`
			}
			err := json.Unmarshal([]byte(tt.input), &patch)
			if tt.wantTypeError {
				var typeErr *json.UnmarshalTypeError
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
				Note opt.PatchField[*string] `json:"note,omitzero"`
			}
			require.NoError(t, json.Unmarshal([]byte(tt.input), &patch))
			got, err := json.Marshal(patch)
			require.NoError(t, err)
			require.Equal(t, tt.input, string(got))
		})
	}
}
