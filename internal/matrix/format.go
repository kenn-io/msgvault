package matrix

import (
	"strconv"
	"strings"

	msgmime "go.kenn.io/msgvault/internal/mime"
	"golang.org/x/net/html"
)

// formattedText converts Matrix HTML with the mail converter, keeping emoji names.
// Code blocks are set aside so one conversion of the message cannot reflow them.
func formattedText(body string) string {
	// The HTML parser drops NUL. Reserve an invalid UTF-8 byte for code markers.
	z := html.NewTokenizer(strings.NewReader(strings.ToValidUTF8(body, "�")))
	inHead := false
	var text, code strings.Builder
	var blocks []string // placeholder and code block pairs
	out, afterPreStart := &text, false
	closePre := func() {
		if block := strings.TrimSuffix(msgmime.StripHTMLFragment(code.String(), true), "\n"); block != "" {
			mark := "\xff" + strconv.Itoa(len(blocks)) + "\xff"
			text.WriteString(mark)
			blocks = append(blocks, mark, block)
		}
		code.Reset()
		out = &text
	}
	for {
		kind := z.Next()
		z.NextIsNotRawText()
		if inHead && kind != html.ErrorToken {
			if kind == html.EndTagToken && z.Token().Data == "head" {
				inHead = false
			}
			continue
		}
		if kind == html.ErrorToken {
			out.WriteString(html.EscapeString(string(z.Raw()))) // an unfinished tag such as "<USD" is literal text
			closePre()
			return strings.Trim(strings.NewReplacer(blocks...).Replace(msgmime.HTMLBodyText(text.String())), "\n")
		}
		stripNewline := afterPreStart
		afterPreStart = false
		if kind == html.TextToken {
			content := z.Token().String()
			if stripNewline {
				content = strings.TrimPrefix(content, "\n")
			}
			out.WriteString(content)
			continue
		}
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken && kind != html.EndTagToken {
			out.Write(z.Raw())
			continue
		}
		raw := string(z.Raw())
		token := z.Token()
		switch {
		case token.Data == "head" && kind == html.StartTagToken:
			inHead = true
		case token.Data == "textarea" || token.Data == "title" || token.Data == "noscript" || token.Data == "iframe":
			// Matrix treats the contents as ordinary formatted message text.
			continue
		case token.Data == "img" && kind != html.EndTagToken:
			out.WriteString(html.EscapeString(emojiAlt(token)))
		case token.Data == "pre" && kind == html.StartTagToken && out == &text:
			text.WriteString(raw)
			out = &code
			afterPreStart = true
		case token.Data == "pre" && kind == html.EndTagToken && out == &code:
			closePre()
			text.WriteString(raw)
		default:
			out.WriteString(raw)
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
