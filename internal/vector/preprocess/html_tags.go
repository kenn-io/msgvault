package preprocess

// IMPORTANT: this file is part of Preprocess(). The preprocessVersion rule
// at the top of preprocess.go applies to it.

import (
	"strings"
	"unicode/utf8"
)

// maxTagValueRunes caps one attribute value, so a stray unmatched quote inside
// a long body cannot swallow the rest of the message.
const maxTagValueRunes = 400

// stripHTMLTags replaces each HTML tag in s with a space. A tag is:
//
//	`</?`                          opening or closing slash
//	`[a-z][a-zA-Z0-9-]*`           tag name (lowercase-leading)
//	`(?:\s+ATTR)*`                 zero or more attributes
//	`\s*/?>`                       optional self-close + `>`
//
// where ATTR is `name=value` with a real `=` and a quoted or unquoted value of
// at most maxTagValueRunes:
//
//	`[a-zA-Z_:][a-zA-Z0-9_:.-]*\s*=\s*(?:"…"|'…'|[^\s>"']+)`
//
// Two constraints exist to keep angle-bracketed prose alive:
//
//   - The tag name must start with a lowercase ASCII letter. HTML emails
//     overwhelmingly use lowercase tags (<p>, <table>, <br/>), while
//     mail-merge / placeholder conventions are Title Case (<First Name>,
//     <Company>, <Aug 6, 2026>). Restricting the leading char to lowercase
//     preserves the placeholders at the cost of leaving rare uppercase
//     `<P>`-style legacy HTML alone. The body of the name still allows mixed
//     case so SVG and custom elements like `viewBox` or `myCustomElement` work.
//
//   - Attributes REQUIRE a literal `=value`. Bareword attribute names alone
//     would match phrases like `<First Last>` — the `=` requirement is the only
//     thing distinguishing `<tag attr=val>` from `<two words>`. Tradeoff:
//     bareword bool attributes like `<input disabled>` do not strip. Rare in
//     body_text.
//
// Survival examples:
//
//	<john@example.com> – `@` not a name body char, fails
//	<https://x.com>    – `:` not a name body char, fails
//	x < 3 and y > 4    – digit after `<`, fails the name-start
//	<First Name>       – capital `F`, fails the lowercase-leading rule
//	<Company>          – capital `C`, fails likewise
//	<Aug 6, 2026>      – capital `A`, fails likewise
//
// This is a scanner because a regular expression reads to the end of the body
// again after every tag it finds inside an unfinished one.
func stripHTMLTags(s string) string {
	var out strings.Builder
	var tags tagScanner
	copied := 0
	for pos := 0; ; {
		open := strings.IndexByte(s[pos:], '<')
		if open < 0 {
			break
		}
		start := pos + open
		end := tags.end(s, start)
		if end < 0 {
			pos = start + 1
			continue
		}
		out.WriteString(s[copied:start])
		out.WriteByte(' ')
		pos, copied = end, end
	}
	if copied == 0 {
		return s
	}
	out.WriteString(s[copied:])
	return out.String()
}

// tagScanner finds where a tag ends. What may follow an attribute value depends
// only on its position, so a position that led nowhere is remembered as a bit in
// dead and never read past again, whichever `<` reaches it.
type tagScanner struct {
	dead []uint64
}

// end returns the offset after the tag that starts at s[start], or -1.
func (t *tagScanner) end(s string, start int) int {
	pos := start + 1
	if pos < len(s) && s[pos] == '/' {
		pos++
	}
	if pos >= len(s) || s[pos] < 'a' || s[pos] > 'z' {
		return -1
	}
	for pos < len(s) && (isASCIIAlnum(s[pos]) || s[pos] == '-') {
		pos++
	}
	first := pos
	for {
		if pos > first {
			if t.dead == nil {
				t.dead = make([]uint64, len(s)/64+1)
			}
			if t.dead[pos/64]&(1<<(pos%64)) != 0 {
				return -1
			}
			// A tag that does end is removed, so this mark is never read then.
			t.dead[pos/64] |= 1 << (pos % 64)
		}
		next := skipTagSpace(s, pos)
		if strings.HasPrefix(s[next:], ">") {
			return next + 1
		}
		if strings.HasPrefix(s[next:], "/>") {
			return next + 2
		}
		if next == pos {
			return -1
		}
		value := tagAttributeValue(s, next)
		if value < 0 {
			return -1
		}
		if pos = tagValueEnd(s, value); pos < 0 {
			return -1
		}
	}
}

// tagAttributeValue returns where the value of the attribute at s[pos] starts, or -1.
func tagAttributeValue(s string, pos int) int {
	if pos >= len(s) || !isASCIIAlnum(s[pos]) && s[pos] != '_' && s[pos] != ':' || s[pos] >= '0' && s[pos] <= '9' {
		return -1
	}
	for pos < len(s) && (isASCIIAlnum(s[pos]) || strings.IndexByte("_:.-", s[pos]) >= 0) {
		pos++
	}
	pos = skipTagSpace(s, pos)
	if pos >= len(s) || s[pos] != '=' {
		return -1
	}
	return skipTagSpace(s, pos+1)
}

// tagValueEnd returns the offset after the attribute value at s[pos], or -1.
func tagValueEnd(s string, pos int) int {
	if pos < len(s) && (s[pos] == '"' || s[pos] == '\'') {
		quote := s[pos]
		pos++
		for runes := 0; pos < len(s); runes++ {
			if s[pos] == quote {
				return pos + 1
			}
			if runes == maxTagValueRunes {
				return -1
			}
			_, size := utf8.DecodeRuneInString(s[pos:])
			pos += size
		}
		return -1
	}
	start := pos
	for runes := 0; pos < len(s) && !isTagSpace(s[pos]) && strings.IndexByte(`>"'`, s[pos]) < 0; runes++ {
		if runes == maxTagValueRunes {
			// Only a self-closing slash may follow a value of the full length.
			break
		}
		_, size := utf8.DecodeRuneInString(s[pos:])
		pos += size
	}
	if pos == start {
		return -1
	}
	return pos
}

func skipTagSpace(s string, pos int) int {
	for pos < len(s) && isTagSpace(s[pos]) {
		pos++
	}
	return pos
}

func isTagSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r'
}

func isASCIIAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
