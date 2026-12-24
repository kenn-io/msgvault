package mime

import (
	"bytes"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jhillyerd/enmime/v2"
)

// undecodedParser shows where base64 data stops. enmime's decoder loses that
// point: it skips padding and reads the letters of any later text as more data.
var undecodedParser = enmime.NewParser(
	enmime.RawContent(true),
	enmime.SetCustomParseMediaType(parseMediaTypeLenient),
)

// restoreBase64Footers separates a base64 body from plain text that mailing
// list software appended to it. Only bodies qualify: a file's bytes identify
// it, so text after a file's data stays a decoding error.
func restoreBase64Footers(raw []byte, root *enmime.Part) {
	// Splitting a multipart message again costs nearly as much as parsing it,
	// so a nested body also needs a decoding error, which most footers cause.
	candidates := root.BreadthMatchAll(func(part *enmime.Part) bool {
		return isBodyPart(part) &&
			strings.EqualFold(part.Header.Get("Content-Transfer-Encoding"), "base64") &&
			(part.Parent == nil || slices.ContainsFunc(part.Errors, isBase64Error))
	})
	if len(candidates) == 0 {
		return
	}
	undecoded, err := undecodedParser.ReadParts(bytes.NewReader(raw))
	if err != nil {
		return
	}
	byID := partsByID(undecoded)
	for _, part := range candidates {
		source := byID[part.PartID]
		if source == nil {
			continue
		}
		data, footer := cutBase64Footer(part, source.Content)
		if len(footer) == 0 {
			continue
		}
		contentType := part.Header.Get("Content-Type")
		decoded, ok := decodeBody(envelopeParser, contentType, "base64", data)
		if !ok {
			continue
		}
		body := decoded.Content
		// List software often writes UTF-8 or ASCII whatever charset the body declares.
		if !utf8.Valid(footer) {
			if decoded, ok := decodeBody(envelopeParser, contentType, "8bit", footer); ok {
				footer = decoded.Content
			}
		}
		if !bytes.HasSuffix(body, []byte("\n")) {
			body = append(body, '\n')
		}
		body = append(body, footer...)
		part.Content = body
		part.Errors = append(slices.DeleteFunc(part.Errors, isBase64Error), &enmime.Error{
			Name:   enmime.ErrorMalformedBase64,
			Detail: "kept the plain text after the base64 data",
		})
	}
}

func isBase64Error(err *enmime.Error) bool {
	return err.Name == enmime.ErrorMalformedBase64
}

// decodeBody decodes content as a part with the given media type. It reports
// false when enmime cannot decode all of it.
func decodeBody(parser *enmime.Parser, contentType, encoding string, content []byte) (*enmime.Part, bool) {
	raw := slices.Concat([]byte("Content-Type: "+contentType+
		"\r\nContent-Transfer-Encoding: "+encoding+"\r\n\r\n"), content)
	decoded, err := parser.ReadParts(bytes.NewReader(raw))
	if err != nil || slices.ContainsFunc(decoded.Errors, func(err *enmime.Error) bool { return err.Severe }) {
		return nil, false
	}
	restoreDeclaredUTF8(raw, decoded)
	return decoded, true
}

// fullBase64Line is the shortest line that is certainly encoded data. Encoders
// wrap at 60 characters or more, and no ordinary word is that long.
const fullBase64Line = 60

// cutBase64Footer returns the encoded data and the plain text after it, without
// the line breaks between them. Quoted or damaged data can look like it ends
// early, but it still decodes to clean text past that point. A footer does not:
// its letters decode to garbage.
func cutBase64Footer(part *enmime.Part, content []byte) (data, footer []byte) {
	cut, next := base64Ends(content)
	// enmime ignores the high bit when it looks for base64 characters. Without
	// any, it already decodes the data correctly and there are no words to keep.
	isEncoded := func(b byte) bool { return isBase64Char(b & 0x7f) }
	if !slices.ContainsFunc(content[cut:], isEncoded) {
		return content, nil
	}
	// The data may have garbage of its own, such as text in the wrong charset.
	allowed, _ := countGarbage(part, content[:cut])
	for _, end := range []int{len(content), next} {
		if garbage, ok := countGarbage(part, content[:end]); ok && garbage <= allowed {
			cut = end
			break
		}
	}
	footer = bytes.TrimLeft(content[cut:], "\r\n")
	if !slices.ContainsFunc(footer, isEncoded) {
		return content, nil
	}
	return content[:cut], footer
}

// statedCharsetParser trusts the declared charset. Detection would pick a
// charset that makes garbage look like text.
var statedCharsetParser = enmime.NewParser(
	enmime.SetCustomParseMediaType(parseMediaTypeLenient),
	enmime.DisableCharacterDetection(true),
)

// countGarbage decodes base64 data and counts the characters that ordinary text
// does not have. It reports false when the data cannot be decoded.
func countGarbage(part *enmime.Part, data []byte) (int, bool) {
	contentType := part.Header.Get("Content-Type")
	// UTF-8 shows garbage best, and ASCII text is also UTF-8.
	_, params, _, err := parseMediaTypeLenient(contentType)
	if charset := params["charset"]; err != nil || charset == "" || strings.EqualFold(charset, "us-ascii") {
		contentType = "text/plain; charset=utf-8"
	}
	decoded, ok := decodeBody(statedCharsetParser, contentType, "base64", data)
	if !ok {
		return 0, false
	}
	// Other charsets have few invalid bytes, so garbage there shows as symbols
	// and characters that text does not use.
	notUTF8 := !isUTF8Charset(decoded.Charset)
	garbage := 0
	for text := decoded.Content; len(text) > 0; {
		r, size := utf8.DecodeRune(text)
		text = text[size:]
		// A replacement character of normal size is text that the sender wrote.
		if r == utf8.RuneError && size == 1 || unicode.IsControl(r) && !unicode.IsSpace(r) ||
			notUTF8 && r > unicode.MaxASCII && (unicode.IsSymbol(r) || !unicode.IsGraphic(r)) {
			garbage++
		}
	}
	return garbage, true
}

// base64Ends returns the first two places where the encoded data may end, or
// the length of content where there is none. Data can end after the padding that
// completes it. It can also end where a line looks like text: the line has a
// character that base64 lacks, and it starts with one, contains a space, or
// follows a blank line. Quote marks before a line do not make it look like text.
func base64Ends(content []byte) (first, next int) {
	// Damage before the last full line of data cannot be the start of a footer.
	lastFull, offset := 0, 0
	for line := range bytes.Lines(content) {
		encoded := bytes.TrimRight(bytes.TrimSpace(trimQuoteMarks(line)), "=")
		if len(encoded) >= fullBase64Line && !slices.ContainsFunc(encoded, func(b byte) bool { return !isBase64Char(b) }) {
			lastFull = offset
		}
		offset += len(line)
	}

	first = len(content)
	chars, padding := 0, 0
	paragraph := 0 // where the first paragraph after the data starts
	offset = 0
	for line := range bytes.Lines(content) {
		start := offset
		offset += len(line)
		line = trimQuoteMarks(line)
		text := bytes.TrimSpace(line)
		if len(text) == 0 {
			if paragraph == 0 && chars > 0 && start >= lastFull {
				paragraph = offset
			}
			continue
		}
		mayBeText := first == len(content) && chars > 0 && start >= lastFull
		hasSpace := bytes.ContainsAny(text, " \t")
		// Padding is at most two characters, so a longer run is a separator.
		separator := bytes.HasPrefix(text, []byte("==="))
		atStart := true
		for i, b := range line {
			switch {
			case b == ' ' || b == '\t' || b == '\r' || b == '\n':
				continue
			case isBase64Char(b):
				chars++
				padding = 0
			case b == '=' && !separator:
				padding++
				if partial := chars % 4; start >= lastFull && partial >= 2 && partial+padding == 4 {
					end := offset - len(line) + i + 1
					if first < len(content) {
						return first, end
					}
					first, mayBeText = end, false
				}
			case mayBeText && paragraph > 0:
				first, mayBeText = paragraph, false
			case mayBeText && (atStart || hasSpace):
				first, mayBeText = start, false
			}
			atStart = false
		}
	}
	return first, len(content)
}

func trimQuoteMarks(line []byte) []byte {
	return bytes.TrimLeft(line, "> \t")
}

func isBase64Char(b byte) bool {
	return 'A' <= b && b <= 'Z' || 'a' <= b && b <= 'z' || '0' <= b && b <= '9' || b == '+' || b == '/'
}
