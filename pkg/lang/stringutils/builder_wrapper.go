// Package stringutils provides helpers for naming, extracting and shortening text.
//
// [Snake]、[Kebab]、[Camel] 和 [Headline] 按标识符的单词边界转换名称；
// [Slug] 将标题中的连续字母和数字转为小写，用连字符连接。
//
// 列表预览可用 [LimitRunes] 按 Unicode 码点截取，截断后才追加后缀。
// 存储字段有字节上限时用 [Truncate]，结果中的省略号也占用预算。
// 提取子串可用 [GetUpTo]、[GetAfterLast] 和 [GetBetween]。
package stringutils

import (
	"fmt"
	"strings"
)

// WriteStrings writes the given strings to the builder, and ignores the error. (The documentation for Builder says it always
// returns a nil error.)
// WriteStrings 将给定字符串写入 builder 并忽略错误（Builder 文档说明其永远返回 nil 错误）。
func WriteStrings(sb *strings.Builder, strings ...string) {
	for _, s := range strings {
		_, _ = sb.WriteString(s)
	}
}

// WriteStringf writes the given formatted string to the builder, and ignores the error.
// WriteStringf 将格式化后的字符串写入 builder 并忽略错误。
func WriteStringf(sb *strings.Builder, format string, args ...any) {
	_, _ = sb.WriteString(fmt.Sprintf(format, args...))
}
