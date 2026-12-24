package mime

import (
	"bytes"
	"fmt"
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
			if params == nil {
				params = make(map[string]string)
			}
			params["charset"] = "utf-8"
		}
		return kind, params, invalid, err
	}),
	enmime.DisableCharacterDetection(true),
	enmime.SetReadPartErrorPolicy(func(*enmime.Part, error) bool { return true }),
)

// restoreDeclaredCharset recovers declarations enmime missed or replaced with a guess.
func restoreDeclaredCharset(raw []byte, root *enmime.Part) {
	candidates := root.BreadthMatchAll(func(part *enmime.Part) bool {
		if isUTF8Charset(part.OrigCharset) {
			return !isUTF8Charset(part.Charset)
		}
		if !isBodyPart(part) && !(part.ContentType == "text/calendar" && part.FileName == "" && part.Disposition == "") {
			return false
		}
		if part.OrigCharset != "" {
			return !strings.EqualFold(part.OrigCharset, part.Charset)
		}
		for _, warning := range part.Errors {
			if warning.Name == enmime.ErrorCharsetConversion {
				return true
			}
		}
		if part.ContentType != "text/html" {
			return false
		}
		// Only non-ASCII bytes or escape sequences (ISO-2022-JP) need decoding.
		for _, b := range part.Content {
			if b >= utf8.RuneSelf || b == '\x1b' {
				_, params, _, _ := parseMediaTypeLenient(part.Header.Get("Content-Type"))
				return params["charset"] == ""
			}
		}
		return false
	})
	if len(candidates) == 0 {
		return
	}

	// Reparse only candidates, retaining enmime's transport decoding. Reverse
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
		if source == nil {
			continue
		}
		data := source.Content
		if utf8.Valid(data) && (isUTF8Charset(part.OrigCharset) || utf8.RuneCount(data) < len(data)) {
			part.Content, part.Charset = data, "utf-8"
			continue
		}
		_, params, _, _ := parseMediaTypeLenient(part.Header.Get("Content-Type"))
		decoded, name := textutil.DecodeDeclared(data, params["charset"], part.ContentType == "text/html")
		switch name {
		case "":
			continue
		case "utf-8":
			if params["charset"] != "" {
				continue
			}
		case "us-ascii", "windows-1252":
			// These default labels often mask another encoding.
			if part.Charset != "" && !strings.EqualFold(part.Charset, name) {
				continue
			}
		}
		if strings.ContainsRune(decoded, utf8.RuneError) && !bytes.ContainsRune(part.Content, utf8.RuneError) {
			continue
		}
		part.Content, part.Charset = []byte(decoded), name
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
			part, readErr := attachmentNameParser.ReadParts(strings.NewReader("Content-Type: text/plain; charset=" + label + "\r\n\r\n" + raw))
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
