package optional

import (
	"encoding/json/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMapErrAndInvalidInput(t *testing.T) {
	got, err := MapErr(New("42"), strconv.Atoi)
	assert.NoError(t, err)
	assert.Equal(t, New(42), got)
	assert.Error(t, got.UnmarshalJSON([]byte(`"bad"`)))
	assert.Equal(t, New(42), got)
}

func TestEmptyLiteral(t *testing.T) {
	empty := Value[int]{}
	assert.True(t, empty.IsZero())
	assert.False(t, New(0).IsZero())
	data, err := json.Marshal(struct {
		Absent  Value[int] `json:"absent,omitzero"`
		Present Value[int] `json:"present,omitzero"`
	}{empty, New(0)})
	assert.NoError(t, err)
	assert.Equal(t, `{"present":0}`, string(data))
	assert.False(t, empty.Valid)
	assert.Equal(t, 5, empty.Or(5))
	assert.Nil(t, empty.Ptr())
	assert.Equal(t, 7, empty.OrCall(func() int { return 7 }))
	assert.Equal(t, 0, empty.OrZero())
	empty.Call(func(int) { t.Fatal("unexpected callback") })
	_, ok := Map(empty, strconv.Itoa).Get()
	assert.False(t, ok)
	assert.False(t, Map(empty, strconv.Itoa).Valid)
	got, err := MapErr(empty, func(int) (int, error) {
		t.Fatal("unexpected conversion")
		return 0, nil
	})
	assert.NoError(t, err)
	assert.False(t, got.Valid)
}

func TestUnmarshalNullClearsOptional(t *testing.T) {
	o := New(42)
	assert.NoError(t, o.UnmarshalJSON([]byte(" \tnull\r\n")))
	assert.False(t, o.Valid)
	assert.Error(t, o.UnmarshalJSON([]byte("null true")))
	assert.False(t, o.Valid)
}

func TestNew(t *testing.T) {
	a := assert.New(t)
	v := "value"

	a.Empty(Value[string]{})
	a.NotEmpty(New(v))
	a.Equal("value", New(v).String())
	a.Equal("value", FromPtr(&v).String())
	a.Equal("", FromPtr[string](nil).String())
}

func TestOk(t *testing.T) {
	s := "ptr to string"
	tests := []struct {
		Optional          Value[string]
		ExpectedIsPresent bool
	}{
		{Value[string]{}, false},
		{New(""), true},
		{New("string"), true},
		{FromPtr((*string)(nil)), false},
		{FromPtr((*string)(&s)), true},
	}

	for _, test := range tests {
		isPresent := test.Optional.Valid

		if isPresent != test.ExpectedIsPresent {
			t.Errorf("%#v Ok got %#v, want %#v", test.Optional, isPresent, test.ExpectedIsPresent)
		}
	}
}

func TestGet(t *testing.T) {
	s := "ptr to string"
	tests := []struct {
		Optional      Value[string]
		ExpectedValue string
		ExpectedOk    bool
	}{
		{Value[string]{}, "", false},
		{New(""), "", true},
		{New("string"), "string", true},
		{FromPtr((*string)(nil)), "", false},
		{FromPtr((*string)(&s)), "ptr to string", true},
	}

	for _, test := range tests {
		value, ok := test.Optional.Get()

		if value != test.ExpectedValue || ok != test.ExpectedOk {
			t.Errorf("%#v Get got %#v, %#v, want %#v, %#v", test.Optional, ok, test.ExpectedOk, value, test.ExpectedValue)
		}
	}
}

func TestGetMap(t *testing.T) {
	a := assert.New(t)

	in := New("value")
	out, ok := Map(in, strings.ToUpper).Get()
	a.True(ok)
	a.Equal("VALUE", out)

	in = Value[string]{}
	out, ok = Map(in, strings.ToUpper).Get()
	a.False(ok)
	a.Equal("", out)
}

func TestPtr(t *testing.T) {
	a := assert.New(t)

	in := New("value")
	out := in.Ptr()
	a.NotNil(out)
	a.Equal("value", *out)

	in = Value[string]{}
	out = in.Ptr()
	a.Nil(out)
}

func TestPtrMap(t *testing.T) {
	a := assert.New(t)

	in := New("value")

	out := Map(in, strings.ToUpper).Ptr()
	a.Equal("VALUE", *out)

	in = Value[string]{}
	out = Map(in, strings.ToUpper).Ptr()
	a.Nil(out)
}

func TestOr(t *testing.T) {
	s := "ptr to string"
	const orElse = "orelse"
	tests := []struct {
		Optional       Value[string]
		ExpectedResult string
	}{
		{Value[string]{}, orElse},
		{New(""), ""},
		{New("string"), "string"},
		{FromPtr((*string)(nil)), orElse},
		{FromPtr((*string)(&s)), "ptr to string"},
	}

	for _, test := range tests {
		result := test.Optional.Or(orElse)

		if result != test.ExpectedResult {
			t.Errorf("%#v OrElse(%#v) got %#v, want %#v", test.Optional, orElse, result, test.ExpectedResult)
		}
	}
}

func TestCall(t *testing.T) {
	s := "ptr to string"
	tests := []struct {
		Optional       Value[string]
		ExpectedCalled bool
		IfCalledValue  string
	}{
		{Value[string]{}, false, ""},
		{New(""), true, ""},
		{New("string"), true, "string"},
		{FromPtr((*string)(nil)), false, ""},
		{FromPtr((*string)(&s)), true, "ptr to string"},
	}

	for _, test := range tests {
		called := false
		test.Optional.Call(func(v string) {
			called = true
			if v != test.IfCalledValue {
				t.Errorf("%#v IfPresent got %#v, want #%v", test.Optional, v, test.IfCalledValue)
			}
		})

		if called != test.ExpectedCalled {
			t.Errorf("%#v IfPresent called %#v, want %#v", test.Optional, called, test.ExpectedCalled)
		}
	}
}

func TestOrCall(t *testing.T) {
	s := "ptr to string"
	const orElse = "orelse"
	tests := []struct {
		Optional       Value[string]
		ExpectedResult string
	}{
		{Value[string]{}, orElse},
		{New(""), ""},
		{New("string"), "string"},
		{FromPtr((*string)(nil)), orElse},
		{FromPtr((*string)(&s)), "ptr to string"},
	}

	for _, test := range tests {
		result := test.Optional.OrCall(func() string { return orElse })

		if result != test.ExpectedResult {
			t.Errorf("%#v OrElse(%#v) got %#v, want %#v", test.Optional, orElse, result, test.ExpectedResult)
		}
	}
}

func TestOrZero(t *testing.T) {
	s := "ptr to string"
	tests := []struct {
		Optional       Value[string]
		ExpectedResult string
	}{
		{Value[string]{}, ""},
		{New(""), ""},
		{New("string"), "string"},
		{FromPtr((*string)(nil)), ""},
		{FromPtr((*string)(&s)), "ptr to string"},
	}

	for _, test := range tests {
		result := test.Optional.OrZero()

		if result != test.ExpectedResult {
			t.Errorf("%#v OrZero() got %#v, want %#v", test.Optional, result, test.ExpectedResult)
		}
	}
}

func TestMap(t *testing.T) {
	a := assert.New(t)

	in := New("value")
	out := Map(in, strings.ToUpper)
	a.Equal("VALUE", out.String())

	in = Value[string]{}
	out = Map(in, strings.ToUpper)
	a.Empty(out)
}

func TestMapErr(t *testing.T) {
	a := assert.New(t)

	valid := New("69")
	invalid := New("value")

	out, err := MapErr(valid, strconv.Atoi)
	a.NoError(err)
	a.Equal(69, out.OrZero())

	out, err = MapErr(invalid, strconv.Atoi)
	a.Error(err)
	a.Equal(0, out.OrZero())

	in := Value[string]{}
	out, err = MapErr(in, strconv.Atoi)
	a.NoError(err, "because input is optionally empty, fn is never called")
	a.Empty(out)
}

func TestJSON(t *testing.T) {
	a := assert.New(t)

	type Data struct {
		ID   string
		Name Value[string]
		Age  Value[int]
	}

	in := Data{
		ID: "southclaws",
	}

	b1, err := json.Marshal(in)
	a.NoError(err)
	a.Equal(`{"ID":"southclaws","Name":null,"Age":null}`, string(b1))

	in.Age = New(69)

	b2, err := json.Marshal(in)
	a.NoError(err)
	a.Equal(`{"ID":"southclaws","Name":null,"Age":69}`, string(b2))

	in.Name = New("Southclaws")

	b3, err := json.Marshal(in)
	a.NoError(err)
	a.Equal(`{"ID":"southclaws","Name":"Southclaws","Age":69}`, string(b3))

	var out Data
	err = json.Unmarshal(b3, &out)
	a.NoError(err)

	a.Equal("southclaws", out.ID)
	a.Equal("Southclaws", out.Name.OrZero())
	a.Equal(69, out.Age.OrZero())

	err = json.Unmarshal(b2, &out)
	a.NoError(err)

	a.Equal("southclaws", out.ID)
	a.Empty(out.Name.OrZero())
	a.Equal(69, out.Age.OrZero())

	err = json.Unmarshal(b1, &out)
	a.NoError(err)

	a.Equal("southclaws", out.ID)
	a.Empty(out.Name)
	a.Empty(out.Age)
}
