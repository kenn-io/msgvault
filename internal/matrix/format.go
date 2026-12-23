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
	z := html.NewTokenizer(strings.NewReader(strings.ReplaceAll(body, "\x00", "")))
	var text, code strings.Builder
	var blocks []string // placeholder and code block pairs
	out, afterPreStart := &text, false
	closePre := func() {
		if block := strings.TrimSuffix(msgmime.StripHTMLFragment(code.String(), true), "\n"); block != "" {
			mark := "\x00" + strconv.Itoa(len(blocks)) + "\x00"
			text.WriteString(mark)
			blocks = append(blocks, mark, block)
		}
		code.Reset()
		out = &text
	}
	for {
		kind := z.Next()
		z.NextIsNotRawText()
		if kind == html.ErrorToken {
			out.Write(z.Raw()) // an unfinished tag such as "<USD" is literal text
			closePre()
			return strings.Trim(strings.NewReplacer(blocks...).Replace(msgmime.StripHTML(text.String())), "\n")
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
