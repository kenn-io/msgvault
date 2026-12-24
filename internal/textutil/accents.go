package textutil

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// FoldAccents lowercases text and removes marks only from Latin letters.
func FoldAccents(value string) string {
	value = strings.ToLower(value)
	if len(value) == utf8.RuneCountInString(value) {
		return value
	}
	var out strings.Builder
	out.Grow(len(value))
	latin := false
	for _, r := range value {
		if unicode.Is(unicode.Mn, r) && latin {
			continue
		}
		latin = unicode.Is(unicode.Latin, r)
		if latin && r >= utf8.RuneSelf {
			for _, part := range norm.NFD.String(string(r)) {
				if !unicode.Is(unicode.Mn, part) {
					out.WriteRune(part)
				}
			}
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}
