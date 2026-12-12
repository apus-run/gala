package number_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/apus-run/gala/pkg/number"
	"github.com/apus-run/gala/pkg/numeric"
)

func TestNumbers(t *testing.T) {
	type reading float32
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"Format separates thousands", number.Format(1234567), "1,234,567"},
		{"Format rounds halves away from zero", number.Format(1234.5), "1,235"},
		{"Format keeps decimals", number.Format(-1234.5, 2), "-1,234.50"},
		{"Format below a thousand", number.Format(int64(999)), "999"},
		{"Format keeps every signed digit", number.Format(int64(-9007199254740993), 2), "-9,007,199,254,740,993.00"},
		{"Format keeps every unsigned digit", number.Format(^uint64(0)), "18,446,744,073,709,551,615"},
		{"Format rounds to tens beyond uint64", number.Format(^uint64(0), -1), "18,446,744,073,709,551,620"},
		{"Format drops the sign of what rounds to zero", number.Format(-0.004, 2), "0.00"},
		{"Percentage drops the sign of what rounds to zero", number.Percentage(-0.2), "0%"},
		{"Abbreviate drops the sign of what rounds to zero", number.Abbreviate(-0.04), "0"},
		{"Currency drops the sign of what rounds to zero", number.Currency(-0.004, "USD"), "$0.00"},
		{"Currency with a sign", number.Currency(1999.5, "USD"), "$1,999.50"},
		{"Currency below zero", number.Currency(-5, "usd"), "-$5.00"},
		{"Currency without a sign", number.Currency(1999.5, "CHF"), "1,999.50 CHF"},
		{"Currency without a minor unit", number.Currency(1999.5, "JPY"), "¥2,000"},
		{"Currency without a minor unit or a sign", number.Currency(-1500000, "krw"), "-1,500,000 KRW"},
		{"Cents", number.Cents(int64(199950), "EUR"), "€1,999.50"},
		{"Cents keeps every minor unit", number.Cents(int64(-1<<63), "USD"), "-$92,233,720,368,547,758.08"},
		{"Ordinal keeps unsigned digits", number.Ordinal(uint64(18446744073709551601)), "18446744073709551601st"},
		{"Ordinal keeps the sign", number.Ordinal(-22), "-22nd"},
		{"Cents without a minor unit", number.Cents(int64(1999), "jpy"), "¥1,999"},
		{"FileSize in bytes", number.FileSize(512), "512 B"},
		{"FileSize in kilobytes", number.FileSize(1536), "1.5 KB"},
		{"FileSize in gigabytes", number.FileSize(int64(5 << 30)), "5 GB"},
		{"Abbreviate below a thousand", number.Abbreviate(950), "950"},
		{"Abbreviate millions", number.Abbreviate(1_250_000), "1.3M"},
		{"Percentage", number.Percentage(87.25), "87%"},
		{"Percentage with decimals", number.Percentage(87.25, 1), "87.3%"},
		{"named float keeps original width", number.Format(reading(1.005), 2), "1.01"},
		{"decimal currency keeps all digits", number.Currency(numeric.MustParse("9007199254740993.005"), "USD"), "$9,007,199,254,740,993.01"},
		{"three minor digits", number.Cents(-1005, "KWD"), "-1.005 KWD"},
		{"four minor digits", number.Cents(125, "CLF"), "0.0125 CLF"},
		{"extreme negative precision", number.Format(math.MaxFloat64, -1000), "0"},
		{"round negative decimal to hundreds", number.Format(numeric.MustParse("-150.00"), -2), "-200"},
		{"positive infinity", number.Format(math.Inf(1)), "+Inf"},
		{"not a number", number.Abbreviate(math.NaN()), "NaN"},
	}
	for _, test := range tests {
		if test.got != test.want {
			t.Errorf("%s: got %q, want %q", test.name, test.got, test.want)
		}
	}
}

func TestFormatRejectsExcessivePrecision(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected precision limit panic")
		}
	}()
	number.Format(1, numeric.MaxScale+1)
}

func TestOrdinals(t *testing.T) {
	for n, want := range map[int]string{1: "1st", 2: "2nd", 3: "3rd", 4: "4th", 11: "11th", 12: "12th", 13: "13th", 22: "22nd", 101: "101st", 111: "111th"} {
		if got := number.Ordinal(n); got != want {
			t.Errorf("Ordinal(%d) = %q, want %q", n, got, want)
		}
	}
}

func ExampleCurrency() {
	price := numeric.MustParse("19.995")
	total := price.Mul(numeric.FromInt(3))
	fmt.Println(total)
	fmt.Println(number.Currency(total, "USD"))
	// Output:
	// 59.985
	// $59.99
}
