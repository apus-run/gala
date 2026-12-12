package sqljson_test

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/pkg/sqljson"
)

type preferences struct {
	Theme  string `json:"theme"`
	Digest bool   `json:"digest"`
}

func TestValueRoundTrip(t *testing.T) {
	type ticket struct {
		Steps sqljson.Value[[]string] `json:"steps"`
	}
	want := ticket{Steps: sqljson.New([]string{"review", "approve"})}
	value, err := want.Steps.Value()
	require.NoError(t, err)
	require.Equal(t, `["review","approve"]`, value)

	const document = `{"steps":["review","approve"]}`
	data, err := json.Marshal(want)
	require.NoError(t, err)
	require.JSONEq(t, document, string(data))
	var got ticket
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, want, got)

	data, err = want.Steps.MarshalJSON()
	require.NoError(t, err)
	require.Equal(t, value, string(data))
	got = ticket{}
	require.NoError(t, got.Steps.UnmarshalJSON(data))
	require.Equal(t, want, got)
}

func TestValueNullAndEmpty(t *testing.T) {
	for _, tc := range []struct {
		column driver.Valuer
		want   string
	}{
		{sqljson.New([]string(nil)), "null"},
		{sqljson.New(map[string]int(nil)), "null"},
		{sqljson.New([]string{}), "[]"},
		{sqljson.New(map[string]int{}), "{}"},
		{sqljson.New((*preferences)(nil)), "null"},
	} {
		value, err := tc.column.Value()
		require.NoError(t, err)
		require.Equal(t, tc.want, value)
	}

	column := sqljson.New(&preferences{Theme: "dark"})
	require.NoError(t, column.Scan(nil))
	require.Equal(t, sqljson.Value[*preferences]{}, column)
	value, err := column.Value()
	require.NoError(t, err)
	require.Nil(t, value)
	require.NoError(t, column.Scan("null"))
	require.True(t, column.Valid)
	require.Nil(t, column.V)
	value, err = column.Value()
	require.NoError(t, err)
	require.Equal(t, "null", value)

	// A non-pointer scalar has no separate Go value for the JSON literal null.
	scalar := sqljson.New(7)
	require.NoError(t, scalar.Scan("null"))
	require.Equal(t, sqljson.New(0), scalar)
	value, err = scalar.Value()
	require.NoError(t, err)
	require.Equal(t, "0", value)
}

func TestValueOmitZero(t *testing.T) {
	type limits struct {
		Quota   sqljson.Value[int]  `json:"quota,omitzero"`
		Enabled sqljson.Value[bool] `json:"enabled,omitzero"`
		Note    sqljson.Value[int]  `json:"note,omitzero"`
		Cap     sqljson.Value[*int] `json:"cap,omitzero"`
	}
	input := limits{
		Quota:   sqljson.New(0),
		Enabled: sqljson.New(false),
		Note:    sqljson.Value[int]{V: 42, Valid: false},
		Cap:     sqljson.New((*int)(nil)),
	}
	require.True(t, input.Note.IsZero())
	require.False(t, input.Quota.IsZero())
	value, err := input.Note.Value()
	require.NoError(t, err)
	require.Nil(t, value)
	const want = `{"quota":0,"enabled":false,"cap":null}`
	data, err := json.Marshal(input)
	require.NoError(t, err)
	require.JSONEq(t, want, string(data))
}

func TestValueDriverScalars(t *testing.T) {
	var id sqljson.Value[int64]
	require.NoError(t, id.Scan(int64(9007199254740993)))
	require.Equal(t, int64(9007199254740993), id.V)
	require.Error(t, id.Scan(1.25))
	require.Equal(t, int64(9007199254740993), id.V)

	var raw sqljson.Raw
	require.NoError(t, raw.Scan(true))
	require.Equal(t, "true", raw.String())
	require.NoError(t, raw.Scan(1.25))
	require.Error(t, raw.Scan(math.NaN()))
	require.Error(t, raw.Scan(math.Inf(1)))
	require.Equal(t, "1.25", raw.String())
}

func TestValueDriverDiagnostics(t *testing.T) {
	for _, value := range []driver.Valuer{
		sqljson.New(preferences{Theme: "private"}),
		sqljson.Array[string]{"private"},
		sqljson.Map[string]{"private": "private"},
		sqljson.Raw(`{"secret":"private"}`),
	} {
		for _, format := range []string{"%v", "%+v", "%#v"} {
			require.Equal(t, fmt.Sprintf("%#v", value), fmt.Sprintf(format, value))
			require.NotContains(t, fmt.Sprintf(format, value), "private")
		}
		data, err := value.Value()
		require.NoError(t, err)
		require.Contains(t, data, "private")
	}
}

func TestValueStorageBytes(t *testing.T) {
	type config struct {
		Timeout time.Duration       `json:"timeout"`
		Tags    []string            `json:"tags"`
		Quota   map[string]int      `json:"quota"`
		Labels  map[string][]string `json:"labels"`
	}
	cfg := config{
		Timeout: 1500 * time.Millisecond,
		Labels:  map[string][]string{"z": nil, "a": {}, "m": {"east"}},
	}
	const encoded = `{"timeout":1500000000,"tags":null,"quota":null,"labels":{"a":[],"m":["east"],"z":null}}`
	for _, tc := range []struct {
		column driver.Valuer
		want   string
	}{
		{sqljson.New(cfg), encoded},
		{sqljson.Array[config]{cfg}, "[" + encoded + "]"},
		{sqljson.Map[config]{"z": cfg, "a": cfg}, `{"a":` + encoded + `,"z":` + encoded + "}"},
		{sqljson.Raw(`{ "z":1, "a":2 }`), `{ "z":1, "a":2 }`},
	} {
		for range 10 {
			got, err := tc.column.Value()
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		}
	}

	// Older producers used Go field names instead of the current tags.
	const legacy = `{"Timeout":1500000000,"Labels":{"z":null,"a":[],"m":["east"]},"extra":true}`
	var col sqljson.Value[config]
	require.NoError(t, col.Scan(legacy))
	require.Equal(t, sqljson.New(cfg), col)
	var array sqljson.Array[config]
	require.NoError(t, array.Scan([]byte("["+legacy+"]")))
	require.Equal(t, cfg, array[0])
	var object sqljson.Map[config]
	require.NoError(t, object.Scan(`{"app":`+legacy+"}"))
	require.Equal(t, cfg, object["app"])
}

func TestValueStorageOptionsStayLocal(t *testing.T) {
	value := sqljson.New([]int(nil))
	dbValue, err := value.Value()
	require.NoError(t, err)
	require.Equal(t, "null", dbValue)
	current, err := json.Marshal(value)
	require.NoError(t, err)
	require.Equal(t, "[]", string(current))
	var column sqljson.Value[preferences]
	require.NoError(t, column.Scan(`{"Theme":"dark"}`))
	require.Equal(t, "dark", column.V.Theme)
	require.ErrorIs(t, json.Unmarshal([]byte(`{"Theme":"light"}`), &column,
		json.RejectUnknownMembers(true)), json.ErrUnknownName)
	require.Equal(t, "dark", column.V.Theme)
}

func TestValueRawDocument(t *testing.T) {
	const document = `{"event":"created","id":9007199254740993}`
	buf := []byte(document)
	var raw sqljson.Value[jsontext.Value]
	require.NoError(t, raw.Scan(buf))
	clear(buf) // Drivers may reuse the buffer after Scan.
	require.Equal(t, document, raw.V.String())
	require.Error(t, raw.Scan(`{"event":`))
	require.Equal(t, document, raw.V.String())
	value, err := raw.Value()
	require.NoError(t, err)
	require.Equal(t, document, value)
	_, err = sqljson.New(jsontext.Value(`not json`)).Value()
	require.Error(t, err)
}

func TestValueReadModifyWritePreservesExtensions(t *testing.T) {
	type settings struct {
		Theme string         `json:"theme"`
		Extra jsontext.Value `json:",embed"`
	}
	var column sqljson.Value[settings]
	require.NoError(t, column.Scan(`{"theme":"dark","future":{"id":9007199254740993}}`))
	column.V.Theme = "light"
	value, err := column.Value()
	require.NoError(t, err)
	var stored map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(value.(string)), &stored))
	require.Equal(t, `"light"`, stored["theme"].String())
	require.Equal(t, `{"id":9007199254740993}`, stored["future"].String())
}

func TestValueRespectsCodecOptions(t *testing.T) {
	column := sqljson.New(preferences{Theme: "old"})
	err := json.Unmarshal([]byte(`{"theme":"new","extra":1}`), &column, json.RejectUnknownMembers(true))
	require.ErrorIs(t, err, json.ErrUnknownName)
	require.Equal(t, "old", column.V.Theme)

	data, err := json.Marshal(sqljson.New([]string(nil)), json.FormatNilSliceAsNull(true))
	require.NoError(t, err)
	require.Equal(t, "null", string(data))
}

func TestValueScanReplacesValue(t *testing.T) {
	var column sqljson.Value[preferences]
	var scanner sql.Scanner = &column
	require.NoError(t, scanner.Scan([]byte(`{"theme":"dark","digest":true}`)))
	require.NoError(t, scanner.Scan(`{"theme":"light"}`))
	require.Equal(t, preferences{Theme: "light"}, column.V)

	original := map[string]int{"a": 1}
	counts := sqljson.New(original)
	require.NoError(t, counts.Scan(`{"b":2}`))
	require.Equal(t, map[string]int{"b": 2}, counts.V)
	require.Equal(t, map[string]int{"a": 1}, original)
}

func TestValueErrorsPreserveValue(t *testing.T) {
	want := preferences{Theme: "dark", Digest: true}
	column := sqljson.New(want)
	var failure *sqljson.Error
	require.ErrorAs(t, column.Scan(42), &failure)
	require.Equal(t, reflect.TypeFor[preferences](), failure.Type)
	require.Equal(t, "decode", failure.Op)
	require.ErrorContains(t, failure.Err, "int")
	var syntax *jsontext.SyntacticError
	require.ErrorAs(t, column.Scan(`{"theme":`), &syntax)
	err := column.Scan(`{"theme":"changed","digest":"private"}`)
	var semantic *json.SemanticError
	require.ErrorAs(t, err, &semantic)
	require.ErrorContains(t, err, "preferences")
	require.NotContains(t, err.Error(), "private")
	require.Equal(t, want, column.V)

	value, err := sqljson.New(make(chan int)).Value()
	require.Nil(t, value)
	require.ErrorAs(t, err, &semantic)
}

var errPrivate = errors.New("private column contents")

type failingValue struct{}

func (failingValue) MarshalJSON() ([]byte, error) { return nil, errPrivate }

func TestValueEncodeError(t *testing.T) {
	column := sqljson.New(failingValue{})
	_, bindErr := column.Value()
	_, directErr := column.MarshalJSON()
	_, streamErr := json.Marshal(column)
	for _, err := range []error{bindErr, directErr, streamErr} {
		var failure *sqljson.Error
		require.ErrorAs(t, err, &failure)
		require.Equal(t, "encode", failure.Op)
		require.Equal(t, reflect.TypeFor[failingValue](), failure.Type)
		require.ErrorIs(t, err, errPrivate)
		require.NotContains(t, err.Error(), "private column contents")
		require.Equal(t, failure.Error(), fmt.Sprintf("%#v", failure))
	}
}

func TestValueDocument(t *testing.T) {
	col := sqljson.New(false)
	data, err := col.MarshalJSON()
	require.NoError(t, err)
	require.Equal(t, "false", string(data))
	require.Error(t, json.Unmarshal([]byte("nul"), &col))
	require.Equal(t, sqljson.New(false), col)
	require.Error(t, col.UnmarshalJSON([]byte("null trailing")))
	require.Equal(t, sqljson.New(false), col)
	require.NoError(t, col.UnmarshalJSON([]byte("true")))
	require.Equal(t, sqljson.New(true), col)
	require.NoError(t, col.UnmarshalJSON([]byte(" null ")))
	require.Equal(t, sqljson.Value[bool]{}, col)
	data, err = col.MarshalJSON()
	require.NoError(t, err)
	require.Equal(t, "null", string(data))

	type model struct {
		Quota sqljson.Value[int] `json:"quota"`
	}
	var got model
	require.NoError(t, json.Unmarshal([]byte(`{"quota":0}`), &got))
	require.Equal(t, sqljson.New(0), got.Quota)
	data, err = json.Marshal(got)
	require.NoError(t, err)
	require.Equal(t, `{"quota":0}`, string(data))
	require.NoError(t, json.Unmarshal([]byte(`{"quota":null}`), &got))
	require.False(t, got.Quota.Valid)
	data, err = json.Marshal(got)
	require.NoError(t, err)
	require.Equal(t, `{"quota":null}`, string(data))
}

func TestValueRespectsV2Options(t *testing.T) {
	col := sqljson.New(42)
	data, err := json.Marshal(col, json.StringifyNumbers(true))
	require.NoError(t, err)
	require.Equal(t, `"42"`, string(data))
	require.Error(t, json.Unmarshal([]byte(`"7"`), &col))
	require.Equal(t, sqljson.New(42), col)
	require.NoError(t, json.Unmarshal([]byte(`"7"`), &col, json.StringifyNumbers(true)))
	require.Equal(t, sqljson.New(7), col)
}

func TestValueNulls(t *testing.T) {
	var col sqljson.Value[*int]
	var scanner sql.Scanner = &col
	var valuer driver.Valuer = col
	value, err := valuer.Value()
	require.NoError(t, err)
	require.Nil(t, value)

	require.NoError(t, scanner.Scan(int64(0)))
	require.True(t, col.Valid)
	require.Equal(t, 0, *col.V)
	require.NoError(t, scanner.Scan("null"))
	require.True(t, col.Valid)
	require.Nil(t, col.V)
	value, err = col.Value()
	require.NoError(t, err)
	require.Equal(t, "null", value)

	require.NoError(t, scanner.Scan([]byte("42")))
	require.NoError(t, scanner.Scan(nil))
	require.Equal(t, sqljson.Value[*int]{}, col)
}

func TestValueReplacesOnlyOnSuccess(t *testing.T) {
	col := sqljson.New(map[string]int{"old": 1})
	old := col.V
	require.NoError(t, col.Scan(`{"new":2}`))
	require.Equal(t, map[string]int{"old": 1}, old)
	require.Error(t, col.Scan(`{"new":3,"other":"invalid"}`))
	require.Error(t, col.Scan(struct{}{}))
	require.Equal(t, sqljson.New(map[string]int{"new": 2}), col)

	require.NoError(t, col.Scan(nil))
	var syntax *jsontext.SyntacticError
	require.ErrorAs(t, col.Scan([]byte(`{"broken":`)), &syntax)
	require.False(t, col.Valid)
	require.Nil(t, col.V)
}

func TestValueNestedCollections(t *testing.T) {
	type settings struct {
		Tags   sqljson.Array[string] `json:"tags"`
		Labels sqljson.Map[string]   `json:"labels"`
	}
	col := sqljson.New(settings{})
	value, err := col.Value()
	require.NoError(t, err)
	require.JSONEq(t, `{"tags":[],"labels":{}}`, value.(string))
	require.NoError(t, col.Scan(`{"tags":["vip"],"labels":{"region":"east"}}`))
	require.Equal(t, "vip", col.V.Tags[0])
	require.Equal(t, "east", col.V.Labels["region"])

	invalid := sqljson.New(map[string]float64{"private": math.NaN()})
	value, err = invalid.Value()
	require.Nil(t, value)
	var semantic *json.SemanticError
	require.ErrorAs(t, err, &semantic)
	require.NotContains(t, fmt.Sprintf("%#v", invalid), "private")
}

func FuzzValueReuse(f *testing.F) {
	for _, seed := range []string{
		"null", " null\n", "null trailing", "{}", `{"theme":"light"}`,
		`{"theme":"new","digest":1}`, `{"theme":"a","theme":"b"}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		// Compare the two paths against their respective standard-library options.
		var want *preferences
		decodeErr := json.Unmarshal(data, &want, json.MatchCaseInsensitiveNames(true))
		original := preferences{Theme: "old", Digest: true}
		col := sqljson.New(&original)
		err := col.Scan(data)
		require.Equal(t, preferences{Theme: "old", Digest: true}, original)
		if decodeErr != nil {
			require.Error(t, err)
			require.True(t, col.Valid)
			require.Same(t, &original, col.V)
		} else {
			require.NoError(t, err)
			require.Equal(t, sqljson.New(want), col)
		}
		require.NoError(t, col.Scan(nil))
		require.Equal(t, sqljson.Value[*preferences]{}, col)
		want = nil
		decodeErr = json.Unmarshal(data, &want)
		err = col.UnmarshalJSON(data)
		if decodeErr != nil {
			require.Error(t, err)
			require.Equal(t, sqljson.Value[*preferences]{}, col)
			return
		}
		require.NoError(t, err)
		require.Equal(t, want != nil, col.Valid)
		require.Equal(t, want, col.V)
	})
}

func BenchmarkValue(b *testing.B) {
	column := sqljson.New(preferences{Theme: "dark", Digest: true})
	b.Run("Value", func(b *testing.B) {
		for b.Loop() {
			if _, err := column.Value(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Scan", func(b *testing.B) {
		data := []byte(`{"theme":"dark","digest":true}`)
		for b.Loop() {
			if err := column.Scan(data); err != nil {
				b.Fatal(err)
			}
		}
	})
}
