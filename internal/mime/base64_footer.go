package mime

import (
	"bytes"
	"slices"
	"strings"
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
		data, footer := cutBase64Footer(source.Content)
		if len(footer) == 0 {
			continue
		}
		body, ok := decodeBody(part, "base64", data)
		if !ok {
			continue
		}
		// List software often writes UTF-8 or ASCII whatever charset the body declares.
		if !utf8.Valid(footer) {
			if decoded, ok := decodeBody(part, "8bit", footer); ok {
				footer = decoded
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

// decodeBody decodes content with the part's own media type and charset. It
// reports false when enmime cannot decode all of it.
func decodeBody(part *enmime.Part, encoding string, content []byte) ([]byte, bool) {
	raw := slices.Concat([]byte("Content-Type: "+part.Header.Get("Content-Type")+
		"\r\nContent-Transfer-Encoding: "+encoding+"\r\n\r\n"), content)
	decoded, err := envelopeParser.ReadParts(bytes.NewReader(raw))
	if err != nil || slices.ContainsFunc(decoded.Errors, func(err *enmime.Error) bool { return err.Severe }) {
		return nil, false
	}
	restoreDeclaredUTF8(raw, decoded)
	return decoded.Content, true
}

// fullBase64Line is the shortest line that is certainly encoded data. Encoders
// wrap at 60 characters or more, and no ordinary word is that long.
const fullBase64Line = 60

// cutBase64Footer returns the encoded data and the plain text after it, without
// the line breaks between them. Text begins after the padding that completes
// the data. Data without padding ends where a line can only be text: it has a
// character that base64 lacks, and it starts with one, contains a space, or
// follows a blank line. Other stray characters are damage the decoder skips.
func cutBase64Footer(content []byte) (data, footer []byte) {
	cut := base64End(content)
	footer = bytes.TrimLeft(content[cut:], "\r\n")
	// enmime ignores the high bit when it looks for base64 characters. Without
	// any, it already decodes the data correctly and there are no words to keep.
	if !slices.ContainsFunc(footer, func(b byte) bool { return isBase64Char(b & 0x7f) }) {
		return content, nil
	}
	return content[:cut], footer
}

func base64End(content []byte) int {
	// Damage before the last full line of data cannot be the start of a footer.
	lastFull, offset := 0, 0
	for line := range bytes.Lines(content) {
		encoded := bytes.TrimRight(bytes.TrimSpace(line), "=")
		if len(encoded) >= fullBase64Line && !slices.ContainsFunc(encoded, func(b byte) bool { return !isBase64Char(b) }) {
			lastFull = offset
		}
		offset += len(line)
	}

	chars, padding := 0, 0
	paragraph := 0 // where the first paragraph after the data starts
	offset = 0
	for line := range bytes.Lines(content) {
		start := offset
		offset += len(line)
		text := bytes.TrimSpace(line)
		if len(text) == 0 {
			if paragraph == 0 && chars > 0 && start >= lastFull {
				paragraph = offset
			}
			continue
		}
		hasDataBefore := chars > 0 && start >= lastFull
		hasSpace := bytes.ContainsAny(text, " \t")
		// Padding is at most two characters, so a longer run is a separator.
		separator := bytes.HasPrefix(text, []byte("==="))
		first := true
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
					return start + i + 1
				}
			case hasDataBefore && paragraph > 0:
				return paragraph
			case hasDataBefore && (first || hasSpace):
				return start
			}
			first = false
		}
	}
	return len(content)
}

func isBase64Char(b byte) bool {
	return 'A' <= b && b <= 'Z' || 'a' <= b && b <= 'z' || '0' <= b && b <= '9' || b == '+' || b == '/'
}
