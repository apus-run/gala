package optional_test

import (
	"fmt"
	"github.com/apus-run/gala/pkg/optional"
	"strconv"
)

func ExampleValue() {
	var count optional.Value[int]
	fmt.Println(count.Or(10))
	count = optional.New(0)
	fmt.Println(count.Get())
	fmt.Println(optional.Map(count, strconv.Itoa).Get())
	// Output:
	// 10
	// 0 true
	// 0 true
}
