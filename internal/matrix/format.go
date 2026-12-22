package matrix

import (
	"strings"
	"unicode"

	msgmime "go.kenn.io/msgvault/internal/mime"
	"golang.org/x/net/html"
)

// formattedText leaves ordinary HTML to the mail converter, but keeps Matrix
// emoji names and the whitespace between pre tags.
func formattedText(body string) string {
	z := html.NewTokenizer(strings.NewReader(body))
	var out, fragment strings.Builder
	pre := false
	first := true
	flush := func(last bool) {
		text := msgmime.StripHTMLFragment(fragment.String(), pre)
		if first {
			text = strings.TrimLeftFunc(text, unicode.IsSpace)
		}
		if last && !pre {
			text = strings.TrimRightFunc(text, unicode.IsSpace)
		}
		out.WriteString(text)
		fragment.Reset()
		first = false
	}
	for {
		kind := z.Next()
		if kind == html.ErrorToken {
			flush(true)
			return out.String()
		}
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken && kind != html.EndTagToken {
			fragment.Write(z.Raw())
			continue
		}
		raw := string(z.Raw())
		token := z.Token()
		switch {
		case token.Data == "img" && kind != html.EndTagToken:
			fragment.WriteString(html.EscapeString(emojiAlt(token)))
		case token.Data == "pre" && kind == html.StartTagToken && !pre:
			fragment.WriteString(raw)
			flush(false)
			pre = true
		case token.Data == "pre" && kind == html.EndTagToken && pre:
			flush(false)
			fragment.WriteString(raw)
			pre = false
		default:
			fragment.WriteString(raw)
		}
	}
}

func emojiAlt(token html.Token) string {
	var alt string
	var emoji bool
	for _, attr := range token.Attr {
		switch attr.Key {
		case "data-mx-emoticon":
			emoji = true
		case "alt":
			alt = attr.Val
		}
	}
	if emoji {
		return alt
	}
	return ""
}
