package matrix

import (
	"strings"

	msgmime "go.kenn.io/msgvault/internal/mime"
	"golang.org/x/net/html"
)

// formattedText leaves ordinary HTML to the mail converter, but keeps Matrix
// emoji names and the whitespace between pre tags.
func formattedText(body string) string {
	z := html.NewTokenizer(strings.NewReader(body))
	var out, fragment strings.Builder
	pre := false
	afterPreStart := false
	flush := func() {
		text := msgmime.StripHTMLFragment(fragment.String(), pre)
		if pre {
			text = strings.TrimSuffix(text, "\n")
		}
		out.WriteString(text)
		fragment.Reset()
	}
	for {
		kind := z.Next()
		z.NextIsNotRawText()
		if kind == html.ErrorToken {
			flush()
			return strings.Trim(out.String(), "\n")
		}
		stripNewline := afterPreStart
		afterPreStart = false
		if kind == html.TextToken {
			text := z.Token().String()
			if stripNewline {
				text = strings.TrimPrefix(text, "\n")
			}
			fragment.WriteString(text)
			continue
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
			flush()
			pre = true
			afterPreStart = true
		case token.Data == "pre" && kind == html.EndTagToken && pre:
			flush()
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
