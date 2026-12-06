package stringutils

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Snake converts an identifier or label to snake_case.
// Consecutive capitals form one word: HTTPServerID becomes http_server_id.
func Snake(s string) string {
	return strings.Join(identifierWords(s), "_")
}

// Kebab converts an identifier or label to kebab-case using the same word
// boundaries as [Snake].
func Kebab(s string) string {
	return strings.Join(identifierWords(s), "-")
}

// Camel converts an identifier or label to lower camel case.
// Acronyms follow the casing of their word position: user_id becomes userId.
func Camel(s string) string {
	words := identifierWords(s)
	if len(words) > 1 {
		capitalizeWords(words[1:])
	}
	return strings.Join(words, "")
}

// Headline converts an identifier or label to space-separated title words.
// For example, HTTPServer becomes Http Server.
func Headline(s string) string {
	words := identifierWords(s)
	capitalizeWords(words)
	return strings.Join(words, " ")
}

// Slug lowercases runs of Unicode letters and digits, joining them with a
// hyphen. Case changes within a run are preserved as one word: BlogPost
// becomes blogpost. Text with no letters or digits produces an empty slug.
func Slug(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), wordSeparator), "-")
}

func wordSeparator(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

func identifierWords(s string) []string {
	var words []string
	for field := range strings.FieldsFuncSeq(s, wordSeparator) {
		start := 0
		var prev rune
		for i, r := range field {
			if i > 0 && unicode.IsUpper(r) {
				next, _ := utf8.DecodeRuneInString(field[i+utf8.RuneLen(r):])
				// Cut before the P in BlogPost and the S in HTTPServer.
				if unicode.IsLower(prev) || unicode.IsDigit(prev) || unicode.IsLower(next) {
					words = append(words, strings.ToLower(field[start:i]))
					start = i
				}
			}
			prev = r
		}
		words = append(words, strings.ToLower(field[start:]))
	}
	return words
}

func capitalizeWords(words []string) {
	for i, word := range words {
		first, n := utf8.DecodeRuneInString(word)
		words[i] = string(unicode.ToTitle(first)) + word[n:]
	}
}
