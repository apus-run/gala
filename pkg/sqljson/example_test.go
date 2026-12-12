package sqljson_test

import (
	"fmt"

	"github.com/apus-run/gala/pkg/sqljson"
)

func ExampleValue_Scan() {
	var quota sqljson.Value[*int]
	for _, src := range []any{nil, "null", []byte("0")} {
		if err := quota.Scan(src); err != nil {
			panic(err)
		}
		switch {
		case !quota.Valid:
			fmt.Println("SQL NULL")
		case quota.V == nil:
			fmt.Println("JSON null")
		default:
			fmt.Println(*quota.V)
		}
	}
	// Output:
	// SQL NULL
	// JSON null
	// 0
}

func ExampleNew() {
	type Settings struct {
		Tags   sqljson.Array[string] `json:"tags"`
		Limits sqljson.Map[int]      `json:"limits"`
	}
	settings := sqljson.New(Settings{Limits: make(sqljson.Map[int])})
	settings.V.Tags = append(settings.V.Tags, "vip")
	settings.V.Limits["users"] = 0
	value, err := settings.Value()
	if err != nil {
		panic(err)
	}
	fmt.Println(value)
	// Output:
	// {"tags":["vip"],"limits":{"users":0}}
}

func ExampleParseRaw() {
	body, err := sqljson.ParseRaw(`{"event":"paid"}`)
	if err != nil {
		panic(err)
	}
	fmt.Println(body.String())
	// Output:
	// {"event":"paid"}
}
