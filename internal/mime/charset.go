package mime

import (
	"bytes"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jhillyerd/enmime/v2"
	"github.com/jhillyerd/enmime/v2/mediatype"
	"go.kenn.io/msgvault/internal/textutil"
)

var declaredCharsetParser = enmime.NewParser(
	enmime.SetCustomParseMediaType(func(value string) (string, map[string]string, []string, error) {
		kind, params, invalid, err := parseMediaTypeLenient(value)
		// Pass text through without transcoding after transfer decoding.
		if strings.HasPrefix(kind, "text/") {
			params["charset"] = "utf-8"
		}
		return kind, params, invalid, err
	}),
	enmime.DisableCharacterDetection(true),
	enmime.MinCharsetDetectRunes(math.MaxInt),
	enmime.SetReadPartErrorPolicy(func(*enmime.Part, error) bool { return true }),
)

func isISO88591Charset(charset string) bool {
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "iso-8859-1", "iso8859-1", "iso8859_1", "iso88591", "iso_8859-1", "iso_8859-1:1987":
		return true
	default:
		return false
	}
}

var rfc2047ISO88591 = regexp.MustCompile(`(?i)(=\?)(?:iso-8859-1|iso8859-1|iso8859_1|iso88591|iso_8859-1|iso_8859-1:1987|us-ascii|ascii)((?:\*[^?\s]+)?\?[bq]\?)`)

// normalizeISO88591EncodedWords rewrites ISO-8859-1 and US-ASCII RFC 2047
// encoded-word labels to Windows-1252 per WHATWG, so MIME word decoders do not
// turn Windows-1252 punctuation (0x80-0x9F) into C1 control characters or
// replacement characters while keeping valid ASCII unchanged.
func normalizeISO88591EncodedWords(value string) string {
	if !strings.Contains(value, "=?") {
		return value
	}
	return rfc2047ISO88591.ReplaceAllString(value, "${1}windows-1252${2}")
}

func normalizeISO88591Headers(root *enmime.Part) {
	for key, values := range root.Header {
		for i, v := range values {
			values[i] = normalizeISO88591EncodedWords(v)
		}
		root.Header[key] = values
	}
}

// restoreDeclaredCharset recovers declarations enmime missed or replaced with a guess.
func restoreDeclaredCharset(raw []byte, root *enmime.Part) map[*enmime.Part][]byte {
	candidates := root.BreadthMatchAll(func(part *enmime.Part) bool {
		if isCalendarPart(part) {
			return true
		}
		if isUTF8Charset(part.OrigCharset) && !isUTF8Charset(part.Charset) {
			return true
		}
		if !isBodyPart(part) {
			return false
		}
		switch strings.ToLower(part.Charset) {
		case "us-ascii", "iso-8859-1", "windows-1252":
			if part.OrigCharset == "" || strings.EqualFold(part.Charset, part.OrigCharset) {
				for _, b := range part.Content {
					if b >= utf8.RuneSelf {
						return true
					}
				}
				return false
			}
		}
		return !isUTF8Charset(part.Charset) || !utf8.Valid(part.Content)
	})
	if len(candidates) == 0 {
		return nil
	}

	// Reparse only candidates, retaining enmime's transport decoding. Reverse
	// transcoding could not recover original bytes lost by a legacy charset decoder.
	declared, err := declaredCharsetParser.ReadParts(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	byID := partsByID(declared)
	calendars := make(map[*enmime.Part][]byte)
	for _, part := range candidates {
		source := byID[part.PartID]
		if source == nil {
			continue
		}
		data := source.Content
		text := data
		if isCalendarPart(part) {
			_, params, _, _ := parseMediaTypeLenient(part.Header.Get("Content-Type"))
			text = []byte(textutil.UnfoldICS(string(data)))
			calLabel := params["charset"]
			if calLabel == "" && isISO88591Charset(part.Charset) {
				calLabel = "windows-1252"
			}
			if textutil.IsNonASCIIUTF8(text) {
				calendars[part] = data
			} else if decoded, name := textutil.DecodeDeclared(text, calLabel, false); name != "" && (isISO88591Charset(part.Charset) || (name != "utf-8" && name != "us-ascii" && name != "windows-1252")) {
				calendars[part] = []byte(decoded)
			}
		}
		calendarDefault := part.OrigCharset == "" && part.Charset != "" && strings.EqualFold(part.ContentType, "text/calendar")
		if (calendarDefault || isUTF8Charset(part.OrigCharset)) && !isUTF8Charset(part.Charset) && utf8.Valid(text) {
			part.Content, part.Charset = data, "utf-8"
			continue
		}
		if !isBodyPart(part) {
			continue
		}
		_, params, _, _ := parseMediaTypeLenient(part.Header.Get("Content-Type"))
		label := params["charset"]
		decodeLabel := label
		if decodeLabel == "" && isISO88591Charset(part.Charset) {
			decodeLabel = "windows-1252"
		}
		decoded, name := textutil.DecodeDeclared(data, decodeLabel, part.ContentType == "text/html")
		switch name {
		case "":
			if decodeLabel == "" && !utf8.Valid(part.Content) {
				part.Content, part.Charset = []byte(textutil.EnsureUTF8(string(data))), "utf-8"
			}
			continue
		case "utf-8", "us-ascii", "windows-1252":
			// Mail clients often use these defaults for other encodings, so keep
			// enmime's detected charset unless enmime decoded as strict ISO-8859-1
			// (which turns Windows-1252 0x80-0x9F bytes into C1 control characters).
			if !isISO88591Charset(part.Charset) && (label == "" || !strings.EqualFold(label, part.Charset)) && !textutil.IsNonASCIIUTF8(data) {
				continue
			}
		}
		part.Content, part.Charset = []byte(decoded), name
	}
	return calendars
}

// partsByID pairs the parts of two parses of the same message.
func partsByID(root *enmime.Part) map[string]*enmime.Part {
	byID := make(map[string]*enmime.Part)
	for _, part := range root.BreadthMatchAll(func(*enmime.Part) bool { return true }) {
		byID[part.PartID] = part
	}
	return byID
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

var extendedSegment = regexp.MustCompile(`(?i)"(?:[^"\\]|\\.)*"|;\s*(?:filename|name)\*[0-9]*\*?\s*=\s*(?:"(?:[^"\\]|\\.)*"|[^;"]*)`)

// Use the body charset table without calling our media type parser recursively.
var attachmentNameParser = enmime.NewParser(enmime.DisableCharacterDetection(true))

func parseAttachmentMediaType(value string) (string, map[string]string, []string, error) {
	kind, params, invalid, err := mediatype.Parse(value)
	if err != nil {
		return kind, params, invalid, fmt.Errorf("parse attachment parameters: %w", err)
	}
	return kind, params, invalid, nil
}

func parseAttachmentParams(value string) (string, map[string]string, []string, error) {
	value = normalizeISO88591EncodedWords(value)
	kind, fallback, invalid, err := parseAttachmentMediaType(value)
	if !strings.Contains(value, "*") {
		return kind, fallback, invalid, err
	}

	// Go's MIME parser joins and unescapes RFC 2231 segments but drops the
	// first segment for unsupported charsets. It returns UTF-8 bytes verbatim,
	// so use that path to assemble the bytes before decoding them once. A leading
	// NUL distinguishes assembled bytes from an ordinary parameter it fell back to.
	original := value
	var encodings map[string]string
	value = extendedName.ReplaceAllStringFunc(value, func(match string) string {
		if match[0] != ';' {
			return match
		}
		m := extendedName.FindStringSubmatchIndex(match)
		label := match[m[4]:m[5]]
		key := strings.ToLower(match[m[2]:m[3]])
		if encodings == nil {
			encodings = make(map[string]string)
		}
		if _, seen := encodings[key]; seen {
			return match
		}
		encodings[key] = label
		if strings.EqualFold(label, "utf-8") || strings.EqualFold(label, "us-ascii") {
			return match
		}
		return match[:m[4]] + "utf-8''%00"
	})
	if value == original {
		return kind, fallback, invalid, err
	}
	// For a split name, Go's fallback can be only its later segments. Read the
	// ordinary parameter separately so that it's the complete name the sender wrote.
	_, ordinary, _, ordinaryErr := parseAttachmentMediaType(extendedSegment.ReplaceAllStringFunc(original, func(match string) string {
		if match[0] != ';' {
			return match
		}
		return ""
	}))
	if ordinaryErr != nil {
		ordinary = nil
	}
	kind, params, invalid, err := parseAttachmentMediaType(value)
	for key, label := range encodings {
		if strings.EqualFold(label, "utf-8") || strings.EqualFold(label, "us-ascii") {
			continue
		}
		plain, hasPlain := ordinary[key]
		if raw, ok := strings.CutPrefix(params[key], "\x00"); ok {
			decodeLabel := label
			if isISO88591Charset(decodeLabel) {
				decodeLabel = "windows-1252"
			}
			part, readErr := attachmentNameParser.ReadParts(strings.NewReader("Content-Type: text/plain; charset=" + decodeLabel + "\r\n\r\n" + raw))
			if readErr == nil && len(part.Errors) == 0 {
				decoded := string(part.Content)
				if decoded != "\uFFFD" && (!hasPlain || !strings.ContainsRune(decoded, utf8.RuneError)) {
					params[key] = decoded
					continue
				}
			}
		}
		if !hasPlain {
			plain, hasPlain = fallback[key]
		}
		if hasPlain {
			params[key] = plain
		} else {
			delete(params, key)
		}
	}
	return kind, params, invalid, err
}
