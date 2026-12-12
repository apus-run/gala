package optional_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"time"

	"github.com/apus-run/gala/pkg/optional"
)

func Example_get() {
	i := 1001
	values := []optional.Value[int]{
		optional.Value[int]{},
		optional.New(1000),
		optional.FromPtr[int](nil),
		optional.FromPtr(&i),
	}

	for _, v := range values {
		if i, ok := v.Get(); ok {
			fmt.Println(i)
		}
	}

	// Output:
	// 1000
	// 1001
}

func Example_call() {
	i := 1001
	values := []optional.Value[int]{
		optional.Value[int]{},
		optional.New(1000),
		optional.FromPtr[int](nil),
		optional.FromPtr(&i),
	}

	for _, v := range values {
		v.Call(func(i int) {
			fmt.Println(i)
		})
	}

	// Output:
	// 1000
	// 1001
}

func Example_else() {
	i := 1001
	values := []optional.Value[int]{
		optional.Value[int]{},
		optional.New(1000),
		optional.FromPtr[int](nil),
		optional.FromPtr(&i),
	}

	for _, v := range values {
		fmt.Println(v.Or(1))
	}

	// Output:
	// 1
	// 1000
	// 1
	// 1001
}

func Example_elseZero() {
	i := 1001
	values := []optional.Value[int]{
		optional.Value[int]{},
		optional.New(1000),
		optional.FromPtr[int](nil),
		optional.FromPtr(&i),
	}

	for _, v := range values {
		fmt.Println(v.OrZero())
	}

	// Output:
	// 0
	// 1000
	// 0
	// 1001
}

func Example_elseFunc() {
	i := 1001
	values := []optional.Value[int]{
		optional.Value[int]{},
		optional.New(1000),
		optional.FromPtr[int](nil),
		optional.FromPtr(&i),
	}

	for _, v := range values {
		fmt.Println(v.OrCall(func() int {
			return 2
		}))
	}

	// Output:
	// 2
	// 1000
	// 2
	// 1001
}

func Example_jsonMarshalOmitEmpty() {
	s := struct {
		Bool    optional.Value[bool]      `json:"bool,omitempty"`
		Byte    optional.Value[byte]      `json:"byte,omitempty"`
		Float32 optional.Value[float32]   `json:"float32,omitempty"`
		Float64 optional.Value[float64]   `json:"float64,omitempty"`
		Int16   optional.Value[int16]     `json:"int16,omitempty"`
		Int32   optional.Value[int32]     `json:"int32,omitempty"`
		Int64   optional.Value[int64]     `json:"int64,omitempty"`
		Int     optional.Value[int]       `json:"int,omitempty"`
		Rune    optional.Value[rune]      `json:"rune,omitempty"`
		String  optional.Value[string]    `json:"string,omitempty"`
		Time    optional.Value[time.Time] `json:"time,omitempty"`
		Uint16  optional.Value[uint16]    `json:"uint16,omitempty"`
		Uint32  optional.Value[uint32]    `json:"uint32,omitempty"`
		Uint64  optional.Value[uint64]    `json:"uint64,omitempty"`
		Uint    optional.Value[uint]      `json:"uint,omitempty"`
		Uintptr optional.Value[uintptr]   `json:"uintptr,omitempty"`
	}{
		Bool:    optional.Value[bool]{},
		Byte:    optional.Value[byte]{},
		Float32: optional.Value[float32]{},
		Float64: optional.Value[float64]{},
		Int16:   optional.Value[int16]{},
		Int32:   optional.Value[int32]{},
		Int64:   optional.Value[int64]{},
		Int:     optional.Value[int]{},
		Rune:    optional.Value[rune]{},
		String:  optional.Value[string]{},
		Time:    optional.Value[time.Time]{},
		Uint16:  optional.Value[uint16]{},
		Uint32:  optional.Value[uint32]{},
		Uint64:  optional.Value[uint64]{},
		Uint:    optional.Value[uint]{},
		Uintptr: optional.Value[uintptr]{},
	}

	output, _ := json.Marshal(s, jsontext.WithIndent("  "))
	fmt.Println(string(output))

	// Output:
	// {}
}

func Example_jsonMarshalEmpty() {
	s := struct {
		Bool    optional.Value[bool]      `json:"bool"`
		Byte    optional.Value[byte]      `json:"byte"`
		Float32 optional.Value[float32]   `json:"float32"`
		Float64 optional.Value[float64]   `json:"float64"`
		Int16   optional.Value[int16]     `json:"int16"`
		Int32   optional.Value[int32]     `json:"int32"`
		Int64   optional.Value[int64]     `json:"int64"`
		Int     optional.Value[int]       `json:"int"`
		Rune    optional.Value[rune]      `json:"rune"`
		String  optional.Value[string]    `json:"string"`
		Time    optional.Value[time.Time] `json:"time"`
		Uint16  optional.Value[uint16]    `json:"uint16"`
		Uint32  optional.Value[uint32]    `json:"uint32"`
		Uint64  optional.Value[uint64]    `json:"uint64"`
		Uint    optional.Value[uint]      `json:"uint"`
		Uintptr optional.Value[uintptr]   `json:"uintptr"`
	}{
		Bool:    optional.Value[bool]{},
		Byte:    optional.Value[byte]{},
		Float32: optional.Value[float32]{},
		Float64: optional.Value[float64]{},
		Int16:   optional.Value[int16]{},
		Int32:   optional.Value[int32]{},
		Int64:   optional.Value[int64]{},
		Int:     optional.Value[int]{},
		Rune:    optional.Value[rune]{},
		String:  optional.Value[string]{},
		Time:    optional.Value[time.Time]{},
		Uint16:  optional.Value[uint16]{},
		Uint32:  optional.Value[uint32]{},
		Uint64:  optional.Value[uint64]{},
		Uint:    optional.Value[uint]{},
		Uintptr: optional.Value[uintptr]{},
	}

	output, _ := json.Marshal(s, jsontext.WithIndent("  "))
	fmt.Println(string(output))

	// Output:
	// {
	//   "bool": null,
	//   "byte": null,
	//   "float32": null,
	//   "float64": null,
	//   "int16": null,
	//   "int32": null,
	//   "int64": null,
	//   "int": null,
	//   "rune": null,
	//   "string": null,
	//   "time": null,
	//   "uint16": null,
	//   "uint32": null,
	//   "uint64": null,
	//   "uint": null,
	//   "uintptr": null
	// }
}

func Example_jsonMarshalPresent() {
	s := struct {
		Bool    optional.Value[bool]      `json:"bool"`
		Byte    optional.Value[byte]      `json:"byte"`
		Float32 optional.Value[float32]   `json:"float32"`
		Float64 optional.Value[float64]   `json:"float64"`
		Int16   optional.Value[int16]     `json:"int16"`
		Int32   optional.Value[int32]     `json:"int32"`
		Int64   optional.Value[int64]     `json:"int64"`
		Int     optional.Value[int]       `json:"int"`
		Rune    optional.Value[rune]      `json:"rune"`
		String  optional.Value[string]    `json:"string"`
		Time    optional.Value[time.Time] `json:"time"`
		Uint16  optional.Value[uint16]    `json:"uint16"`
		Uint32  optional.Value[uint32]    `json:"uint32"`
		Uint64  optional.Value[uint64]    `json:"uint64"`
		Uint    optional.Value[uint]      `json:"uint"`
		Uintptr optional.Value[uintptr]   `json:"uintptr"`
	}{
		Bool:    optional.New(true),
		Byte:    optional.New[byte](1),
		Float32: optional.New[float32](2.1),
		Float64: optional.New(2.2),
		Int16:   optional.New[int16](3),
		Int32:   optional.New[int32](4),
		Int64:   optional.New[int64](5),
		Int:     optional.New(6),
		Rune:    optional.New[rune](7),
		String:  optional.New("string"),
		Time:    optional.New(time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC)),
		Uint16:  optional.New[uint16](8),
		Uint32:  optional.New[uint32](9),
		Uint64:  optional.New[uint64](10),
		Uint:    optional.New[uint](11),
		Uintptr: optional.New[uintptr](12),
	}

	output, _ := json.Marshal(s, jsontext.WithIndent("  "))
	fmt.Println(string(output))

	// Output:
	// {
	//   "bool": true,
	//   "byte": 1,
	//   "float32": 2.1,
	//   "float64": 2.2,
	//   "int16": 3,
	//   "int32": 4,
	//   "int64": 5,
	//   "int": 6,
	//   "rune": 7,
	//   "string": "string",
	//   "time": "2006-01-02T15:04:05Z",
	//   "uint16": 8,
	//   "uint32": 9,
	//   "uint64": 10,
	//   "uint": 11,
	//   "uintptr": 12
	// }
}

func Example_jsonUnmarshalEmpty() {
	s := struct {
		Bool    optional.Value[bool]      `json:"bool"`
		Byte    optional.Value[byte]      `json:"byte"`
		Float32 optional.Value[float32]   `json:"float32"`
		Float64 optional.Value[float64]   `json:"float64"`
		Int16   optional.Value[int16]     `json:"int16"`
		Int32   optional.Value[int32]     `json:"int32"`
		Int64   optional.Value[int64]     `json:"int64"`
		Int     optional.Value[int]       `json:"int"`
		Rune    optional.Value[rune]      `json:"rune"`
		String  optional.Value[string]    `json:"string"`
		Time    optional.Value[time.Time] `json:"time"`
		Uint16  optional.Value[uint16]    `json:"uint16"`
		Uint32  optional.Value[uint32]    `json:"uint32"`
		Uint64  optional.Value[uint64]    `json:"uint64"`
		Uint    optional.Value[uint]      `json:"uint"`
		Uintptr optional.Value[uintptr]   `json:"uintptr"`
	}{}

	x := `{}`
	err := json.Unmarshal([]byte(x), &s)
	fmt.Println("error:", err)
	fmt.Println("Bool:", s.Bool.Valid)
	fmt.Println("Byte:", s.Byte.Valid)
	fmt.Println("Float32:", s.Float32.Valid)
	fmt.Println("Float64:", s.Float64.Valid)
	fmt.Println("Int16:", s.Int16.Valid)
	fmt.Println("Int32:", s.Int32.Valid)
	fmt.Println("Int64:", s.Int64.Valid)
	fmt.Println("Int:", s.Int.Valid)
	fmt.Println("Rune:", s.Rune.Valid)
	fmt.Println("String:", s.String.Valid)
	fmt.Println("Time:", s.Time.Valid)
	fmt.Println("Uint16:", s.Uint16.Valid)
	fmt.Println("Uint32:", s.Uint32.Valid)
	fmt.Println("Uint64:", s.Uint64.Valid)
	fmt.Println("Uint64:", s.Uint64.Valid)
	fmt.Println("Uint:", s.Uint.Valid)
	fmt.Println("Uintptr:", s.Uint.Valid)

	// Output:
	// error: <nil>
	// Bool: false
	// Byte: false
	// Float32: false
	// Float64: false
	// Int16: false
	// Int32: false
	// Int64: false
	// Int: false
	// Rune: false
	// String: false
	// Time: false
	// Uint16: false
	// Uint32: false
	// Uint64: false
	// Uint64: false
	// Uint: false
	// Uintptr: false
}

func Example_jsonUnmarshalPresent() {
	s := struct {
		Bool    optional.Value[bool]      `json:"bool"`
		Byte    optional.Value[byte]      `json:"byte"`
		Float32 optional.Value[float32]   `json:"float32"`
		Float64 optional.Value[float64]   `json:"float64"`
		Int16   optional.Value[int16]     `json:"int16"`
		Int32   optional.Value[int32]     `json:"int32"`
		Int64   optional.Value[int64]     `json:"int64"`
		Int     optional.Value[int]       `json:"int"`
		Rune    optional.Value[rune]      `json:"rune"`
		String  optional.Value[string]    `json:"string"`
		Time    optional.Value[time.Time] `json:"time"`
		Uint16  optional.Value[uint16]    `json:"uint16"`
		Uint32  optional.Value[uint32]    `json:"uint32"`
		Uint64  optional.Value[uint64]    `json:"uint64"`
		Uint    optional.Value[uint]      `json:"uint"`
		Uintptr optional.Value[uintptr]   `json:"uintptr"`
	}{}

	x := `{
   "bool": false,
   "byte": 0,
   "float32": 0,
   "float64": 0,
   "int16": 0,
   "int32": 0,
   "int64": 0,
   "int": 0,
   "rune": 0,
   "string": "string",
   "time": "0001-01-01T00:00:00Z",
   "uint16": 0,
   "uint32": 0,
   "uint64": 0,
   "uint": 0,
   "uintptr": 0
 }`
	err := json.Unmarshal([]byte(x), &s)
	fmt.Println("error:", err)
	fmt.Println("Bool:", s.Bool.Valid, s.Bool)
	fmt.Println("Byte:", s.Byte.Valid, s.Byte)
	fmt.Println("Float32:", s.Float32.Valid, s.Float32)
	fmt.Println("Float64:", s.Float64.Valid, s.Float64)
	fmt.Println("Int16:", s.Int16.Valid, s.Int16)
	fmt.Println("Int32:", s.Int32.Valid, s.Int32)
	fmt.Println("Int64:", s.Int64.Valid, s.Int64)
	fmt.Println("Int:", s.Int.Valid, s.Int)
	fmt.Println("Rune:", s.Rune.Valid, s.Rune)
	fmt.Println("String:", s.String.Valid, s.String)
	fmt.Println("Time:", s.Time.Valid, s.Time)
	fmt.Println("Uint16:", s.Uint16.Valid, s.Uint16)
	fmt.Println("Uint32:", s.Uint32.Valid, s.Uint32)
	fmt.Println("Uint64:", s.Uint64.Valid, s.Uint64)
	fmt.Println("Uint64:", s.Uint64.Valid, s.Uint64)
	fmt.Println("Uint:", s.Uint.Valid, s.Uint)
	fmt.Println("Uintptr:", s.Uint.Valid, s.Uint)

	// Output:
	// error: <nil>
	// Bool: true false
	// Byte: true 0
	// Float32: true 0
	// Float64: true 0
	// Int16: true 0
	// Int32: true 0
	// Int64: true 0
	// Int: true 0
	// Rune: true 0
	// String: true string
	// Time: true 0001-01-01 00:00:00 +0000 UTC
	// Uint16: true 0
	// Uint32: true 0
	// Uint64: true 0
	// Uint64: true 0
	// Uint: true 0
	// Uintptr: true 0
}
