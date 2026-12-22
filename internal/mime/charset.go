package mime

import (
	"bytes"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jhillyerd/enmime/v2"
	"github.com/jhillyerd/enmime/v2/mediatype"
	"golang.org/x/net/html/charset"
	"golang.org/x/text/encoding"
)

var declaredCharsetParser = enmime.NewParser(
	enmime.SetCustomParseMediaType(parseMediaTypeLenient),
	enmime.DisableCharacterDetection(true),
	enmime.SetReadPartErrorPolicy(func(*enmime.Part, error) bool { return true }),
)

// restoreDeclaredUTF8 keeps valid UTF-8 content when charset detection prefers
// a legacy encoding. Detection still recovers parts with incorrect declarations.
func restoreDeclaredUTF8(raw []byte, root *enmime.Part) {
	candidates := root.BreadthMatchAll(func(part *enmime.Part) bool {
		return isUTF8Charset(part.OrigCharset) && !isUTF8Charset(part.Charset)
	})
	if len(candidates) == 0 {
		return
	}

	// Reparse only actual overrides, retaining enmime's transport decoding. Reverse
	// transcoding could not recover original bytes lost by a legacy charset decoder.
	declared, err := declaredCharsetParser.ReadParts(bytes.NewReader(raw))
	if err != nil {
		return
	}
	byID := make(map[string]*enmime.Part)
	for _, part := range declared.BreadthMatchAll(func(*enmime.Part) bool { return true }) {
		byID[part.PartID] = part
	}
	for _, part := range candidates {
		source := byID[part.PartID]
		if source == nil || !utf8.Valid(source.Content) {
			continue
		}
		part.Content = source.Content
	}
}

func isUTF8Charset(charset string) bool {
	switch strings.ToLower(charset) {
	case "utf-8", "utf8", "unicode-1-1-utf-8", "utf8mb4":
		return true
	default:
		return false
	}
}

// Skip quoted strings so a semicolon inside an ordinary filename can't start a parameter.
var extendedName = regexp.MustCompile(`(?i)"(?:[^"\\]|\\.)*"|;\s*(filename|name)\*(?:0\*)?\s*=\s*"?([^'";\s]+)'[^'";]*'`)

func parseAttachmentParams(value string) (string, map[string]string, []string, error) {
	if !strings.Contains(value, "*") {
		return mediatype.Parse(value)
	}

	// Go's MIME parser joins and unescapes RFC 2231 segments but drops the
	// first segment for unsupported charsets. It returns UTF-8 bytes verbatim,
	// so use that path to assemble the bytes before decoding them once.
	var encodings map[string]encoding.Encoding
	value = extendedName.ReplaceAllStringFunc(value, func(match string) string {
		if match[0] != ';' {
			return match
		}
		m := extendedName.FindStringSubmatchIndex(match)
		label := match[m[4]:m[5]]
		enc, canonical := charset.Lookup(label)
		if enc == nil || canonical == "utf-8" || strings.EqualFold(label, "us-ascii") {
			return match
		}
		if encodings == nil {
			encodings = make(map[string]encoding.Encoding)
		}
		encodings[strings.ToLower(match[m[2]:m[3]])] = enc
		return match[:m[4]] + "utf-8''"
	})
	kind, params, invalid, err := mediatype.Parse(value)
	for key, enc := range encodings {
		if raw, ok := params[key]; ok {
			if decoded, decodeErr := enc.NewDecoder().String(raw); decodeErr == nil {
				params[key] = decoded
			}
		}
	}
	return kind, params, invalid, err
}
