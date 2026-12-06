package numeric_test

import (
	"encoding/json"
	"fmt"

	"github.com/apus-run/gala/pkg/lang/numeric"
)

func ExampleParse() {
	for _, input := range []string{"48.00", "1.25e2", "1,200.00"} {
		value, err := numeric.Parse(input)
		if err != nil {
			fmt.Printf("invalid amount %q\n", input)
			continue
		}
		fmt.Println(value, value.Scale())
	}
	// Output:
	// 48.00 2
	// 125 0
	// invalid amount "1,200.00"
}

func ExampleDecimal_Div() {
	total := numeric.MustParse("7.50")
	share := total.Div(numeric.FromInt(4), 2)
	fmt.Println(share, total)
	fmt.Println(total.Neg().Div(numeric.FromInt(4), 2))
	// Output:
	// 1.88 7.50
	// -1.88
}

func ExampleDecimal_Equal() {
	a, b := numeric.New(15, 1), numeric.New(150, 2)
	fmt.Println(a, b, a.Equal(b))
	fmt.Println(a.Scale(), b.Scale())
	// Output:
	// 1.5 1.50 true
	// 1 2
}

func ExampleDecimal_MarshalJSON() {
	var amount numeric.Decimal
	if err := json.Unmarshal([]byte(`9007199254740993.50`), &amount); err != nil {
		panic(err)
	}
	data, err := json.Marshal(amount)
	if err != nil {
		panic(err)
	}
	fmt.Println(string(data))
	// Output: "9007199254740993.50"
}

func ExampleDecimal_Scan() {
	var amount numeric.Decimal
	if err := amount.Scan([]byte("48.00")); err != nil {
		panic(err)
	}
	value, err := amount.Value()
	if err != nil {
		panic(err)
	}
	fmt.Printf("SQL parameter: %T %q\n", value, value)
	fmt.Println("NULL rejected:", amount.Scan(nil) != nil)
	// Output:
	// SQL parameter: string "48.00"
	// NULL rejected: true
}
