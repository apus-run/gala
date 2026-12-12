// Package number formats numbers for display using English separators and unit
// suffixes. Use numeric.Decimal or integer minor units for exact amounts.
//
// [Format] 对整数精确分组，也可指定小数位数。[Abbreviate] 按千缩写计数，
// [FileSize] 按 1024 换算字节，[Percentage] 接收已经换算好的百分数。
//
// [Currency] 接收主单位金额，可直接传入 [numeric.Decimal]。
// 若数据库存的是最小货币单位的有符号整数，用 [Cents] 按币种换算。
package number

import (
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/apus-run/gala/pkg/numeric"
)

type signed interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64
}

type integer interface {
	signed | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr
}

// Number accepts built-in integer and floating-point types, their named
// equivalents, and exact decimal values.
type Number interface {
	integer | ~float32 | ~float64 | numeric.Decimal
}

// decimalValue preserves the bit width of named floats and all integer digits.
// Non-finite floats have no decimal representation and retain their Go spelling.
func decimalValue[N Number](n N) (numeric.Decimal, string) {
	if d, ok := any(n).(numeric.Decimal); ok {
		return d, ""
	}
	v := reflect.ValueOf(n)
	switch {
	case v.CanInt():
		return numeric.FromInt(v.Int()), ""
	case v.CanUint():
		u := v.Uint()
		if u <= math.MaxInt64 {
			return numeric.FromInt(int64(u)), ""
		}
		return numeric.MustParse(strconv.FormatUint(u, 10)), ""
	default:
		f := v.Float()
		s := strconv.FormatFloat(f, 'g', -1, v.Type().Bits())
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return numeric.Decimal{}, s
		}
		return numeric.MustParse(s), ""
	}
}

// Format inserts thousands separators and rounds halves away from zero. The
// optional precision defaults to zero. Negative precision rounds to tens,
// hundreds, etc. Its absolute value may not exceed numeric.MaxScale.
func Format[N Number](n N, decimals ...int) string {
	places := 0
	if len(decimals) > 0 {
		places = decimals[0]
	}
	if places < -numeric.MaxScale || places > numeric.MaxScale {
		panic("number: precision exceeds 1000")
	}
	d, special := decimalValue(n)
	if special != "" {
		return special
	}
	if places < 0 {
		unit := numeric.MustParse("1e" + strconv.Itoa(-places))
		d = d.Div(unit, 0).Mul(unit)
	} else {
		d = d.Round(places)
	}
	whole, fraction, point := strings.Cut(d.String(), ".")
	digits, negative := strings.CutPrefix(whole, "-")
	var b strings.Builder
	if negative {
		b.WriteByte('-')
	}
	for i := range len(digits) {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(digits[i])
	}
	if point {
		b.WriteByte('.')
		b.WriteString(fraction)
	}
	return b.String()
}

// Percentage formats n in percentage points (87.25 means 87.25 percent).
func Percentage[N Number](n N, decimals ...int) string {
	return Format(n, decimals...) + "%"
}

// Ordinal formats an integer with its English ordinal suffix.
func Ordinal[N integer](n N) string {
	magnitude := uint64(n)
	sign := ""
	if n < 0 {
		sign, magnitude = "-", -magnitude
	}
	suffix := "th"
	if mod := magnitude % 100; mod < 11 || mod > 13 {
		switch magnitude % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return sign + strconv.FormatUint(magnitude, 10) + suffix
}

// Abbreviate uses decimal K, M, B and T suffixes and at most one fractional digit.
func Abbreviate[N Number](n N) string {
	return scaled(n, 1000, []string{"", "K", "M", "B", "T"})
}

// FileSize uses binary steps of 1024 and the display labels B through PB.
func FileSize[N Number](n N) string {
	return scaled(n, 1024, []string{" B", " KB", " MB", " GB", " TB", " PB"})
}

func scaled[N Number](n N, step int64, suffixes []string) string {
	d, special := decimalValue(n)
	if special != "" {
		return special
	}
	magnitude := d.Abs()
	i, divisor := 0, int64(1)
	for i+1 < len(suffixes) && magnitude.Cmp(numeric.FromInt(divisor*step)) >= 0 {
		divisor *= step
		i++
	}
	value := d.Div(numeric.FromInt(divisor), 1).String()
	return strings.TrimSuffix(value, ".0") + suffixes[i]
}

// Currency displays an amount in major units. Common currencies have a prefix
// symbol; others use a trailing uppercase code. Unlisted scales default to two.
func Currency[N Number](amount N, code string) string {
	code = strings.ToUpper(code)
	text := Format(amount, currencyScale(code))
	unsigned, negative := strings.CutPrefix(text, "-")
	sign := ""
	if negative {
		sign = "-"
	}
	if symbol := currencySymbols[code]; symbol != "" {
		return sign + symbol + unsigned
	}
	return text + " " + code
}

var currencySymbols = map[string]string{
	"USD": "$", "EUR": "€", "GBP": "£", "JPY": "¥", "CAD": "CA$", "AUD": "A$",
}

// Cents displays an integer in the currency's minor units (whole yen for JPY,
// thousandths for KWD). It preserves every digit of the input.
func Cents[N signed](minor N, code string) string {
	code = strings.ToUpper(code)
	return Currency(numeric.New(int64(minor), int32(currencyScale(code))), code)
}

func currencyScale(code string) int {
	switch code {
	case "BIF", "CLP", "DJF", "GNF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "UYI", "VND", "VUV", "XAF", "XOF", "XPF":
		return 0
	case "BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND":
		return 3
	case "CLF", "UYW":
		return 4
	default:
		return 2
	}
}
