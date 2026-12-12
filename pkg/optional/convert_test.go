package optional_test

import (
	"encoding/json/v2"
	"strconv"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/apus-run/gala/pkg/optional"
)

func foo1() (int, bool) {
	return 1, true
}

func foo2() optional.Value[int] {
	return optional.New(1)
}

func Benchmark(b *testing.B) {
	b.Run("(int,bool)", func(b *testing.B) {
		for i := 0; i <= b.N; i++ {
			v, ok := foo1()
			if !ok || v != 1 {
				b.FailNow()
			}
		}
	})
	b.Run("Value", func(b *testing.B) {
		for i := 0; i <= b.N; i++ {
			o := foo2()
			if !o.Valid || o.V != 1 {
				b.FailNow()
			}
		}
	})
}

func TestValue_ValueOrZero(t *testing.T) {
	t.Run("invalid", func(t *testing.T) {
		var o optional.Value[int]
		assert.EqualValues(t, 0, o.OrZero())
	})
	t.Run("invalid, has value", func(t *testing.T) {
		o := optional.Value[int]{Valid: false, V: 123}
		assert.EqualValues(t, 0, o.OrZero())
	})
	t.Run("valid", func(t *testing.T) {
		o := optional.New(123)
		assert.EqualValues(t, 123, o.OrZero())
	})
}

func TestValue_UnmarshalJSON(t *testing.T) {
	t.Run("invalid", func(t *testing.T) {
		var o optional.Value[bool]
		err := o.UnmarshalJSON([]byte("null"))
		if assert.NoError(t, err) {
			assert.False(t, o.Valid)
		}
	})
	t.Run("bool, true", func(t *testing.T) {
		var o optional.Value[bool]
		err := o.UnmarshalJSON([]byte("true"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.True(t, o.V)
		}
	})
	t.Run("bool, false", func(t *testing.T) {
		var o optional.Value[bool]
		err := o.UnmarshalJSON([]byte("false"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.False(t, o.V)
		}
	})
	t.Run("int", func(t *testing.T) {
		var o optional.Value[int]
		err := o.UnmarshalJSON([]byte("123"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.EqualValues(t, 123, o.V)
		}
	})
	t.Run("string", func(t *testing.T) {
		var o optional.Value[string]
		err := o.UnmarshalJSON([]byte("\"Hello\""))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.EqualValues(t, "Hello", o.V)
		}
	})
	t.Run("time.Time", func(t *testing.T) {
		var o optional.Value[time.Time]
		now, err := time.Parse(time.RFC3339, "2022-10-10T14:12:02Z")
		require.NoError(t, err)
		err = o.UnmarshalJSON([]byte("\"" + now.Format(time.RFC3339) + "\""))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.EqualValues(t, now, o.V)
		}
	})
	t.Run("uuid.UUID", func(t *testing.T) {
		var o optional.Value[uuid.UUID]
		err := o.UnmarshalJSON([]byte("\"b3b6173c-6dd4-45a6-bcb8-9b74acb037be\""))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.EqualValues(t, "b3b6173c-6dd4-45a6-bcb8-9b74acb037be", o.V.String())
		}
	})
}

func TestValue_MarshalJSON(t *testing.T) {
	t.Run("invalid", func(t *testing.T) {
		var o optional.Value[bool]
		v, err := o.MarshalJSON()
		if assert.NoError(t, err) {
			assert.EqualValues(t, "null", v)
		}
	})
	t.Run("bool, true", func(t *testing.T) {
		o := optional.New(true)
		v, err := o.MarshalJSON()
		if assert.NoError(t, err) {
			assert.EqualValues(t, "true", v)
		}
	})
	t.Run("bool, false", func(t *testing.T) {
		o := optional.New(false)
		v, err := o.MarshalJSON()
		if assert.NoError(t, err) {
			assert.EqualValues(t, "false", v)
		}
	})
	t.Run("int", func(t *testing.T) {
		o := optional.New(123)
		v, err := o.MarshalJSON()
		if assert.NoError(t, err) {
			assert.EqualValues(t, "123", v)
		}
	})
	t.Run("string", func(t *testing.T) {
		o := optional.New("World")
		v, err := o.MarshalJSON()
		if assert.NoError(t, err) {
			assert.EqualValues(t, "\"World\"", v)
		}
	})
	t.Run("time.Time", func(t *testing.T) {
		now := time.Now()
		o := optional.New(now)
		v, err := o.MarshalJSON()
		if assert.NoError(t, err) {
			assert.EqualValues(t, "\""+now.Format(time.RFC3339Nano)+"\"", v)
		}
	})
	t.Run("uuid.UUID", func(t *testing.T) {
		id := uuid.New()
		o := optional.New(id)
		v, err := o.MarshalJSON()
		if assert.NoError(t, err) {
			assert.EqualValues(t, "\""+id.String()+"\"", v)
		}
	})
}

func TestValue_UnmarshalText(t *testing.T) {
	t.Run("invalid, empty", func(t *testing.T) {
		var o optional.Value[bool]
		err := o.UnmarshalText([]byte{})
		if assert.NoError(t, err) {
			assert.False(t, o.Valid)
		}
	})
	t.Run("invalid, null", func(t *testing.T) {
		var o optional.Value[bool]
		err := o.UnmarshalText([]byte("null"))
		if assert.NoError(t, err) {
			assert.False(t, o.Valid)
		}
	})
	t.Run("bool, true", func(t *testing.T) {
		var o optional.Value[bool]
		err := o.UnmarshalText([]byte("true"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.True(t, o.V)
		}
	})
	t.Run("bool, false", func(t *testing.T) {
		var o optional.Value[bool]
		err := o.UnmarshalText([]byte("false"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.False(t, o.V)
		}
	})
	t.Run("int", func(t *testing.T) {
		var o optional.Value[int]
		err := o.UnmarshalText([]byte("123"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.EqualValues(t, 123, o.V)
		}
	})
	t.Run("string", func(t *testing.T) {
		var o optional.Value[string]
		err := o.UnmarshalText([]byte("Hello"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.EqualValues(t, "Hello", o.V)
		}
	})
	t.Run("time.Time", func(t *testing.T) {
		var o optional.Value[time.Time]
		now, err := time.Parse(time.RFC3339, "2022-10-10T14:12:02Z")
		require.NoError(t, err)
		err = o.UnmarshalText([]byte("2022-10-10T14:12:02Z"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.EqualValues(t, now, o.V)
		}
	})
	t.Run("uuid.UUID", func(t *testing.T) {
		var o optional.Value[uuid.UUID]
		err := o.UnmarshalText([]byte("b3b6173c-6dd4-45a6-bcb8-9b74acb037be"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.EqualValues(t, "b3b6173c-6dd4-45a6-bcb8-9b74acb037be", o.V.String())
		}
	})
}

func TestValue_Scan(t *testing.T) {
	t.Run("bool, true", func(t *testing.T) {
		var o optional.Value[bool]
		err := o.Scan([]byte("true"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.True(t, o.V)
		}
	})
	t.Run("bool, false", func(t *testing.T) {
		var o optional.Value[bool]
		err := o.Scan([]byte("false"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.False(t, o.V)
		}
	})
	t.Run("int", func(t *testing.T) {
		var o optional.Value[int]
		err := o.Scan([]byte("123"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.EqualValues(t, 123, o.V)
		}
	})
	t.Run("string", func(t *testing.T) {
		var o optional.Value[string]
		err := o.Scan([]byte("Hello"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.EqualValues(t, "Hello", o.V)
		}
	})
	t.Run("time.Time", func(t *testing.T) {
		var o optional.Value[time.Time]
		now := time.Now()
		err := o.Scan(now)
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.EqualValues(t, now, o.V)
		}
	})
	t.Run("uuid.UUID", func(t *testing.T) {
		var o optional.Value[uuid.UUID]
		err := o.Scan([]byte("b3b6173c-6dd4-45a6-bcb8-9b74acb037be"))
		if assert.NoError(t, err) {
			assert.True(t, o.Valid)
			assert.EqualValues(t, "b3b6173c-6dd4-45a6-bcb8-9b74acb037be", o.V.String())
		}
	})
}

func TestValue_MarshalText(t *testing.T) {
	t.Run("invalid", func(t *testing.T) {
		var o optional.Value[bool]
		v, err := o.MarshalText()
		if assert.NoError(t, err) {
			assert.Len(t, v, 0)
		}
	})
	t.Run("bool, true", func(t *testing.T) {
		o := optional.New(true)
		v, err := o.MarshalText()
		if assert.NoError(t, err) {
			assert.EqualValues(t, "true", v)
		}
	})
	t.Run("bool, false", func(t *testing.T) {
		o := optional.New(false)
		v, err := o.MarshalText()
		if assert.NoError(t, err) {
			assert.EqualValues(t, "false", v)
		}
	})
	t.Run("int", func(t *testing.T) {
		o := optional.New(123)
		v, err := o.MarshalText()
		if assert.NoError(t, err) {
			assert.EqualValues(t, "123", v)
		}
	})
	t.Run("string", func(t *testing.T) {
		o := optional.New("World")
		v, err := o.MarshalText()
		if assert.NoError(t, err) {
			assert.EqualValues(t, "World", v)
		}
	})
	t.Run("time.Time", func(t *testing.T) {
		now := time.Now()
		o := optional.New(now)
		v, err := o.MarshalText()
		if assert.NoError(t, err) {
			assert.EqualValues(t, now.Format(time.RFC3339Nano), v)
		}
	})
	t.Run("uuid.UUID", func(t *testing.T) {
		id := uuid.New()
		o := optional.New(id)
		v, err := o.MarshalText()
		if assert.NoError(t, err) {
			assert.EqualValues(t, id.String(), v)
		}
	})
}

func TestValue_Value(t *testing.T) {
	t.Run("invalid", func(t *testing.T) {
		var o optional.Value[bool]
		v, err := o.Value()
		if assert.NoError(t, err) {
			assert.Nil(t, v)
		}
	})
	t.Run("bool, true", func(t *testing.T) {
		o := optional.New(true)
		v, err := o.Value()
		if assert.NoError(t, err) {
			assert.EqualValues(t, true, v)
		}
	})
	t.Run("bool, false", func(t *testing.T) {
		o := optional.New(false)
		v, err := o.Value()
		if assert.NoError(t, err) {
			assert.EqualValues(t, false, v)
		}
	})
	t.Run("int", func(t *testing.T) {
		o := optional.New(123)
		v, err := o.Value()
		if assert.NoError(t, err) {
			assert.EqualValues(t, 123, v)
			assert.IsType(t, int64(123), v)
		}
	})
	t.Run("string", func(t *testing.T) {
		o := optional.New("World")
		v, err := o.Value()
		if assert.NoError(t, err) {
			assert.EqualValues(t, "World", v)
		}
	})
	t.Run("time.Time", func(t *testing.T) {
		now := time.Now()
		o := optional.New(now)
		v, err := o.Value()
		if assert.NoError(t, err) {
			assert.EqualValues(t, now, v)
		}
	})
	t.Run("uuid.UUID", func(t *testing.T) {
		id := uuid.New()
		o := optional.New(id)
		v, err := o.Value()
		if assert.NoError(t, err) {
			assert.EqualValues(t, id.String(), v)
		}
	})
}

func TestInvalidInputsPreserveValue(t *testing.T) {
	flag := optional.New(true)
	require.Error(t, flag.UnmarshalText([]byte("1")))
	require.Equal(t, optional.New(true), flag)
	n := optional.New(17)
	require.Error(t, n.UnmarshalText([]byte("x")))
	require.Error(t, n.Scan("x"))
	require.Equal(t, optional.New(17), n)
	require.NoError(t, n.Scan(nil))
	require.Equal(t, optional.Value[int]{}, n)
	var id optional.Value[uuid.UUID]
	require.Error(t, id.UnmarshalText([]byte("invalid")))
	var unsupported optional.Value[struct{}]
	require.Error(t, unsupported.UnmarshalText([]byte("x")))
	_, err := optional.New(struct{}{}).MarshalText()
	require.Error(t, err)
}

func TestJSON(t *testing.T) {
	{
		var v *int
		expect, _ := json.Marshal(v)
		actual, _ := json.Marshal(optional.FromPtr(v))
		assert.Equal(t, string(expect), string(actual))
	}
	{
		v := new(1)
		expect, _ := json.Marshal(v)
		actual, _ := json.Marshal(optional.FromPtr(v))
		assert.Equal(t, string(expect), string(actual))
	}
	{
		v := new("test")
		expect, _ := json.Marshal(v)
		actual, _ := json.Marshal(optional.FromPtr(v))
		assert.Equal(t, string(expect), string(actual))
	}

	// Simple.
	{
		bs, err := json.Marshal(optional.New("test"))
		assert.Nil(t, err)
		assert.Equal(t, `"test"`, string(bs))
	}
	{
		bs, err := json.Marshal(optional.Value[string]{})
		assert.Nil(t, err)
		assert.Equal(t, `null`, string(bs))
	}

	{ // Bidirect
		before := optional.New("test")
		bs, err := json.Marshal(before)
		assert.Nil(t, err)

		var after1 optional.Value[int]
		err = json.Unmarshal(bs, &after1)
		assert.NotNil(t, err)
		assert.Equal(t, optional.Value[int]{}, after1)

		var after2 optional.Value[float64]
		err = json.Unmarshal(bs, &after2)
		assert.NotNil(t, err)
		assert.Equal(t, optional.Value[float64]{}, after2)

		var after3 optional.Value[string]
		err = json.Unmarshal(bs, &after3)
		assert.Nil(t, err)
		assert.Equal(t, before, after3)
	}

	{ // Unmarshal
		var o optional.Value[string]
		err := json.Unmarshal([]byte(`"test"`), &o)
		assert.Nil(t, err)
		assert.Equal(t, optional.New("test"), o)
	}
	{ // Unmarshal nil
		var o optional.Value[string]
		err := json.Unmarshal([]byte(`null`), &o)
		assert.Nil(t, err)
		assert.Equal(t, optional.Value[string]{}, o)
	}

	// Struct field
	{
		type Foo struct {
			Bar optional.Value[int] `json:"bar"`
		}

		foo1 := Foo{optional.New(0)}
		bs1, err := json.Marshal(foo1)
		assert.Nil(t, err)
		assert.Equal(t, `{"bar":0}`, string(bs1))

		foo2 := Foo{}
		bs2, err := json.Marshal(foo2)
		assert.Nil(t, err)
		assert.Equal(t, `{"bar":null}`, string(bs2))

		foo3 := Foo{}
		err = json.Unmarshal(bs1, &foo3)
		assert.Nil(t, err)
		assert.Equal(t, foo1, foo3)

		foo4 := Foo{}
		err = json.Unmarshal(bs2, &foo4)
		assert.Nil(t, err)
		assert.Equal(t, foo2, foo4)

		type Fooo struct {
			Bar *optional.Value[int] `json:"bar"`
		}

		foo5 := Fooo{}
		err = json.Unmarshal(bs1, &foo5)
		assert.Nil(t, err)
		assert.Equal(t, foo1.Bar, *foo5.Bar)

		foo6 := Fooo{}
		err = json.Unmarshal(bs2, &foo6)
		assert.Nil(t, err)
		assert.True(t, foo6.Bar == nil)
	}
}

func TestOMap(t *testing.T) {
	assert.Equal(t, optional.New("1"), optional.Map(optional.New(1), strconv.Itoa))
	assert.Equal(t, optional.Value[string]{}, optional.Map(optional.Value[int]{}, strconv.Itoa))

	f := func(v int) string { panic("function should not be called") }
	assert.Equal(t, optional.Value[string]{}, optional.Map(optional.Value[int]{}, f))
}

func TestOThen(t *testing.T) {
	do := func(v int) optional.Value[string] {
		return optional.New(strconv.Itoa(v))
	}
	doNil := func(v int) optional.Value[string] {
		return optional.Value[string]{}
	}
	assert.Equal(t, optional.New("1"), optional.Then(optional.New(1), do))
	assert.Equal(t, optional.Value[string]{}, optional.Then(optional.New(1), doNil))
	assert.Equal(t, optional.Value[string]{}, optional.Then(optional.Value[int]{}, do))
	assert.Equal(t, optional.Value[string]{}, optional.Then(optional.Value[int]{}, doNil))

	f := func(v int) optional.Value[string] { panic("function should not be called") }
	assert.Equal(t, optional.Value[string]{}, optional.Then(optional.Value[int]{}, f))
}

func TestOPtr(t *testing.T) {
	assert.Equal(t, new(10), optional.New(10).Ptr())
	assert.Equal(t, true, optional.Value[int]{}.IsZero())

	// Test modify.
	{
		o := optional.New(10)
		ptr := o.Ptr()
		*ptr = 1
		assert.Equal(t, optional.New(10), o)
		assert.True(t, o.Ptr() != o.Ptr()) // o is copied
	}
}

func TestValueTextBoundaries(t *testing.T) {
	for _, text := range []string{"", "null"} {
		v := optional.New(text)
		_, err := v.MarshalText()
		assert.Error(t, err)
		b, err := json.Marshal(v)
		require.NoError(t, err)
		var got optional.Value[string]
		require.NoError(t, json.Unmarshal(b, &got))
		require.Equal(t, v, got)
	}
	_, err := optional.New(time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)).MarshalText()
	require.Error(t, err)
	_, err = optional.New((*time.Time)(nil)).MarshalText()
	require.Error(t, err)
}
