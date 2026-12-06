package number_test

import (
	"fmt"

	"github.com/apus-run/gala/pkg/lang/number"
)

func ExampleFormat() {
	fmt.Println(number.Format(uint64(9007199254740993)))
	fmt.Println(number.Format(12.5, 2))
	fmt.Println(number.Format(-1250, -2))
	// Output:
	// 9,007,199,254,740,993
	// 12.50
	// -1,300
}

func ExampleAbbreviate() {
	fmt.Println(number.Abbreviate(2_450_000))
	// Output: 2.5M
}

func ExampleFileSize() {
	fmt.Println(number.FileSize(1023))
	fmt.Println(number.FileSize(1024))
	fmt.Println(number.FileSize(2560))
	// Output:
	// 1023 B
	// 1 KB
	// 2.5 KB
}

func ExamplePercentage() {
	fmt.Println(number.Percentage(12.75, 1))
	fmt.Println(number.Percentage(0.5, 1))
	// Output:
	// 12.8%
	// 0.5%
}

func ExampleOrdinal() {
	fmt.Println(number.Ordinal(112), number.Ordinal(122))
	// Output: 112th 122nd
}

func ExampleCents() {
	const minorUnits = 1250
	fmt.Println(number.Cents(minorUnits, "usd"))
	fmt.Println(number.Cents(minorUnits, "JPY"))
	fmt.Println(number.Cents(minorUnits, "KWD"))
	// Output:
	// $12.50
	// ¥1,250
	// 1.250 KWD
}
