package stringutils

import (
	"strings"
	"unicode/utf8"
)

// TruncateOptions are the extra options to be passed when truncating a string
// TruncateOptions 是截断字符串时可附加的选项。
type TruncateOptions interface {
	process(s string) string
}

// WordOriented implies that the cut off will be the end of the last word instead of
// truncating in the middle of a word. If MaxCutOff is greater than zero, this determines
// the maximum number of bytes that can be cut off, otherwise we'll relax the
// restriction of cutting off at a word boundary.
// WordOriented 表示截断点落在最后一个词的词尾而不是词中间。MaxCutOff 大于零时，
// 它限定最多可截掉的字节数；否则放宽“必须在词边界截断”的限制。
type WordOriented struct {
	// MaxCutOff is the maximum number of bytes that can be cut off | 最多可截掉的字节数
	MaxCutOff int
}

func (w WordOriented) process(s string) string {
	// We'll need to search for a word break not from the end of the string but from three characters before the end of
	// the string, since we're going to append "...".
	// 搜索词边界时不是从字符串末尾开始，而是从末尾往前 3 个字符开始，因为末尾要追加 "..."。
	if len(s) < 3 {
		// If the length is shorter than 3, we cannot shorten it further since we're always appending '...' at the end.
		// 长度小于 3 时无法再缩短，因为末尾总要追加 '...'。
		return strings.TrimSpace(s)
	}

	idx := strings.LastIndex(s[:len(s)-2], " ")
	if idx == -1 || (w.MaxCutOff > 0 && idx < len(s)-w.MaxCutOff) {
		if len(s) > 3 {
			return bytePrefix(s, len(s)-3) + "..."
		}
		return s
	}

	trimmed := strings.TrimSpace(s[:idx])
	if trimmed == "" {
		return ""
	}
	return trimmed + "..."
}

// Truncate limits the entire result, including any ellipsis, to maxLen bytes.
// Valid UTF-8 stays valid. A nonpositive limit returns an empty string.
// Truncate 限制结果的总字节数，截断时保留完整的 UTF-8 字符。
func Truncate(s string, maxLen int, options ...TruncateOptions) string {
	if maxLen <= 0 {
		return ""
	}
	if len(s) <= maxLen {
		return s
	}
	s = bytePrefix(s, maxLen)
	for _, o := range options {
		s = o.process(s)
	}
	return s
}

// bytePrefix cuts at a rune boundary. The caller supplies a byte offset < len(s).
func bytePrefix(s string, end int) string {
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// LimitRunes keeps the first n Unicode code points and appends suffix only
// when text is omitted. The suffix is outside the limit. A nonpositive limit
// retains no text. Combining marks and joined emoji may span multiple runes.
// LimitRunes 按 rune 截取展示文本；发生截断时追加 suffix，后缀另计。
func LimitRunes(s string, n int, suffix string) string {
	for i := range s {
		if n <= 0 {
			return s[:i] + suffix
		}
		n--
	}
	return s
}
