package constraints_test

import (
	"testing"

	"github.com/apus-run/gala/pkg/lang/constraints"
)

// Compile all constraints with defined types, including non-default widths.
func TestNamedUnderlyingTypes(t *testing.T) {
	type count int32
	type size uint64
	type price float64
	type signal complex128
	type code string
	checkTypes[count, size, size, price, price, signal, code]()
}

func checkTypes[S constraints.Signed, U constraints.Unsigned, I constraints.Integer, F constraints.Float, N constraints.Number, C constraints.Complex, O constraints.Ordered]() {
}
