package pst

import (
	"bytes"
	"errors"
	"fmt"
	"mime"
	"strings"
	"unicode/utf8"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/rotisserie/eris"
	"go.kenn.io/msgvault/internal/textutil"
	"golang.org/x/net/html"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
)

// MAPI property IDs read directly from PropertyContext when go-pst's
// generated properties.Message drops their wire type or omits them.
const (
	propIDBody             uint16 = 0x1000 // PidTagBody
	propIDHTML             uint16 = 0x1013 // PidTagHtml / PidTagBodyHtml
	propIDInternetCodepage uint16 = 0x3FDE // PidTagInternetCodepage
	propIDMessageCodepage  uint16 = 0x3FFD // PidTagMessageCodepage
)

// ErrBodyTooLarge reports a message body property that exceeds the configured
// size limit.
var ErrBodyTooLarge = errors.New("message body exceeds size limit")

// readMessageBodies reads plain-text and HTML bodies within maxBytes (when
// maxBytes > 0). Hydrated Unicode strings from go-pst are reused directly;
// binary HTML (PidTagHtml) and String8 bodies that go-pst drops are read from
// PropertyContext with bounded allocations.
func readMessageBodies(
	msg *pstlib.Message,
	hydratedText, hydratedHTML string,
	maxBytes int64,
) (bodyText, bodyHTML string, err error) {
	bounded := maxBytes > 0
	remaining := maxBytes

	bodyText, err = readBodyProperty(msg, hydratedText, propIDBody, remaining, bounded)
	if err != nil {
		return "", "", err
	}
	if bounded {
		remaining -= int64(len(bodyText))
	}

	bodyHTML, err = readBodyProperty(msg, hydratedHTML, propIDHTML, remaining, bounded)
	if err != nil {
		return bodyText, "", err
	}
	return bodyText, bodyHTML, nil
}

func readBodyProperty(
	msg *pstlib.Message,
	hydrated string,
	propID uint16,
	limit int64,
	bounded bool,
) (string, error) {
	if hydrated != "" {
		return checkBodyLimit(trimBodyString(hydrated), limit, bounded)
	}
	if msg.PropertyContext == nil {
		return "", nil
	}

	reader, err := msg.PropertyContext.GetPropertyReader(propID, msg.LocalDescriptors)
	if eris.Is(err, pstlib.ErrPropertyNotFound) || eris.Is(err, pstlib.ErrPropertyNoData) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read property 0x%04x: %w", propID, err)
	}
	return decodeBodyReader(reader, msg, propID == propIDHTML, limit, bounded)
}

func decodeBodyReader(
	reader pstlib.PropertyReader,
	msg *pstlib.Message,
	isHTML bool,
	limit int64,
	bounded bool,
) (string, error) {
	var decode func([]byte) (string, error)
	switch reader.Property.Type {
	case pstlib.PropertyTypeString:
		decode = func(data []byte) (string, error) {
			decoded, err := unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder().Bytes(data)
			if err != nil {
				return "", fmt.Errorf("decode property 0x%04x: %w", reader.Property.ID, err)
			}
			return trimBodyString(string(decoded)), nil
		}
	case pstlib.PropertyTypeString8:
		decode = func(data []byte) (string, error) {
			// Per [MS-OXCMSG], PtypString8 uses PidTagMessageCodepage first.
			return decodeBodyBytes(data, readCodepage(msg, propIDMessageCodepage), readCodepage(msg, propIDInternetCodepage), isHTML, false), nil
		}
	case pstlib.PropertyTypeBinary:
		if !isHTML {
			return "", fmt.Errorf("property 0x%04x has unsupported type %d", reader.Property.ID, reader.Property.Type)
		}
		decode = func(data []byte) (string, error) {
			// Per [MS-OXCMSG], PidTagHtml (PtypBinary) uses PidTagInternetCodepage first.
			return decodeBodyBytes(data, readCodepage(msg, propIDInternetCodepage), readCodepage(msg, propIDMessageCodepage), true, true), nil
		}
	default:
		return "", fmt.Errorf("property 0x%04x has unsupported type %d", reader.Property.ID, reader.Property.Type)
	}

	data, err := readPropertyBytes(reader, limit, bounded)
	if err != nil || len(data) == 0 {
		return "", err
	}
	body, err := decode(data)
	if err != nil {
		return "", err
	}
	return checkBodyLimit(body, limit, bounded)
}

func readPropertyBytes(reader pstlib.PropertyReader, limit int64, bounded bool) ([]byte, error) {
	if reader.HeapOnNodeReader == nil {
		return nil, fmt.Errorf("property 0x%04x missing heap-on-node reader", reader.Property.ID)
	}
	size := reader.Size()
	if size < 0 {
		return nil, fmt.Errorf("property 0x%04x has negative size %d", reader.Property.ID, size)
	}
	if size == 0 {
		return nil, nil
	}
	if bounded && size > limit {
		return nil, ErrBodyTooLarge
	}
	data := make([]byte, size)
	if _, err := reader.ReadAt(data, 0); err != nil {
		return nil, fmt.Errorf("read property 0x%04x: %w", reader.Property.ID, err)
	}
	return data, nil
}

func checkBodyLimit(body string, limit int64, bounded bool) (string, error) {
	if bounded && int64(len(body)) > limit {
		return "", ErrBodyTooLarge
	}
	return body, nil
}

// readCodepage returns a MAPI integer32 code page property, or 0 when absent or
// unreadable so body decoding falls back to HTML metadata and charset detection
// rather than discarding the message.
func readCodepage(msg *pstlib.Message, propID uint16) int32 {
	if msg.PropertyContext == nil {
		return 0
	}
	r, err := msg.PropertyContext.GetPropertyReader(propID, msg.LocalDescriptors)
	if err != nil {
		return 0
	}
	cp, err := r.GetInteger32()
	if err != nil {
		return 0
	}
	return cp
}

// decodeBodyBytes converts raw PST body bytes (PtypBinary or PtypString8) to
// UTF-8. Precedence:
//  1. Explicit UTF-8 / UTF-16 BOM (stripped).
//  2. Primary MAPI code page (PidTagInternetCodepage for binary HTML,
//     PidTagMessageCodepage for String8).
//  3. Explicit HTML <meta> charset when HTML has no usable primary code page
//     (or violates a UTF-8/ASCII declaration).
//  4. Full-buffer UTF-8 validity (preserving valid UTF-8 over machine-locale
//     fallback code pages when fallbackIsLocale is true).
//  5. Fallback MAPI code page, then textutil.EnsureUTF8.
func decodeBodyBytes(data []byte, primaryCP, fallbackCP int32, isHTML, fallbackIsLocale bool) string {
	if len(data) == 0 {
		return ""
	}

	// 1. Honor and strip explicit BOMs before consulting code page metadata.
	switch {
	case bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}):
		trimmed := bytes.TrimRight(data[3:], "\x00")
		if utf8.Valid(trimmed) {
			return string(trimmed)
		}
		data = trimmed
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}):
		if decoded, err := unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder().Bytes(data); err == nil {
			return trimBodyString(string(decoded))
		}
	case bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		if decoded, err := unicode.UTF16(unicode.BigEndian, unicode.UseBOM).NewDecoder().Bytes(data); err == nil {
			return trimBodyString(string(decoded))
		}
	}

	// 2. Apply primary MAPI code page when declared.
	if primaryCP != 0 {
		if decoded, ok := decodeWithCodepage(data, primaryCP); ok {
			return decoded
		}
	}

	trimmed := bytes.TrimRight(data, "\x00")

	// 3. For HTML with no usable primary declaration, honor an explicit <meta>
	// charset before checking UTF-8 validity (legacy encodings such as GBK or
	// ISO-2022-JP can produce byte sequences that are also valid UTF-8).
	if isHTML {
		if enc := htmlMetaEncoding(trimmed); enc != nil {
			if decoded, err := enc.NewDecoder().Bytes(trimmed); err == nil {
				return trimBodyString(string(decoded))
			}
		}
	}

	// 4. Preserve valid UTF-8 unless fallbackCP names an encoding that overlaps
	// with valid ASCII/UTF-8 bytes (UTF-16, ISO-2022-JP, HZ-GB-2312) or a
	// non-locale fallback code page was explicitly declared.
	if utf8.Valid(trimmed) && !mustDecodeFallback(fallbackCP, trimmed) {
		if fallbackIsLocale || fallbackCP == 0 || fallbackCP == 65001 || fallbackCP == 20127 {
			return string(trimmed)
		}
	}

	// 5. Try fallback code page, then fall back to heuristic UTF-8 recovery.
	if fallbackCP != 0 && fallbackCP != primaryCP {
		if decoded, ok := decodeWithCodepage(data, fallbackCP); ok {
			return decoded
		}
	}
	if utf8.Valid(trimmed) {
		return string(trimmed)
	}
	return textutil.EnsureUTF8(string(trimmed))
}

func decodeWithCodepage(data []byte, cp int32) (string, bool) {
	switch cp {
	case 65001: // UTF-8
		trimmed := bytes.TrimRight(data, "\x00")
		if utf8.Valid(trimmed) {
			return trimBodyString(string(trimmed)), true
		}
		return "", false
	case 20127: // US-ASCII; non-ASCII or ESC bytes violate 20127 and fall through to <meta>/UTF-8/fallback
		trimmed := bytes.TrimRight(data, "\x00")
		if isPureASCII(trimmed) {
			return string(trimmed), true
		}
		return "", false
	}

	enc := codepageEncodings[cp]
	if enc == nil {
		return "", false
	}
	decoded, err := enc.NewDecoder().Bytes(data)
	if err != nil {
		return "", false
	}
	// Trim trailing NULs after decoding so UTF-16 code units whose low byte is
	// 0x00 (such as U+4E00) are not truncated.
	return trimBodyString(string(decoded)), true
}

func isPureASCII(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 || c == 0x1b {
			return false
		}
	}
	return true
}

func mustDecodeFallback(cp int32, trimmed []byte) bool {
	switch cp {
	case 1200, 1201:
		return true
	case 50220, 50221, 50222:
		return bytes.IndexByte(trimmed, 0x1b) >= 0
	case 52936:
		return bytes.Contains(trimmed, []byte("~{"))
	default:
		return false
	}
}

func trimBodyString(s string) string {
	return strings.TrimRight(strings.TrimPrefix(s, "\ufeff"), "\x00")
}

// codepageEncodings maps Windows code page identifiers (MS-OXCMSG / Win32 NLS)
// directly to golang.org/x/text encodings.
var codepageEncodings = map[int32]encoding.Encoding{
	866:   charmap.CodePage866,
	874:   charmap.Windows874,
	932:   japanese.ShiftJIS,
	936:   simplifiedchinese.GBK,
	949:   korean.EUCKR,
	950:   traditionalchinese.Big5,
	1200:  unicode.UTF16(unicode.LittleEndian, unicode.UseBOM),
	1201:  unicode.UTF16(unicode.BigEndian, unicode.UseBOM),
	1250:  charmap.Windows1250,
	1251:  charmap.Windows1251,
	1252:  charmap.Windows1252,
	1253:  charmap.Windows1253,
	1254:  charmap.Windows1254,
	1255:  charmap.Windows1255,
	1256:  charmap.Windows1256,
	1257:  charmap.Windows1257,
	1258:  charmap.Windows1258,
	10000: charmap.Macintosh,
	10007: charmap.MacintoshCyrillic,
	20866: charmap.KOI8R,
	21866: charmap.KOI8U,
	28591: charmap.Windows1252, // WHATWG treats ISO-8859-1 as Windows-1252
	28592: charmap.ISO8859_2,
	28593: charmap.ISO8859_3,
	28594: charmap.ISO8859_4,
	28595: charmap.ISO8859_5,
	28596: charmap.ISO8859_6,
	28597: charmap.ISO8859_7,
	28598: charmap.ISO8859_8,
	28599: charmap.Windows1254, // WHATWG treats ISO-8859-9 as Windows-1254
	28600: charmap.ISO8859_10,
	28603: charmap.ISO8859_13,
	28604: charmap.ISO8859_14,
	28605: charmap.ISO8859_15,
	28606: charmap.ISO8859_16,
	38598: charmap.ISO8859_8I,
	50220: japanese.ISO2022JP,
	50221: japanese.ISO2022JP,
	50222: japanese.ISO2022JP,
	51932: japanese.EUCJP,
	51936: simplifiedchinese.GBK,
	51949: korean.EUCKR,
	52936: simplifiedchinese.HZGB2312,
	54936: simplifiedchinese.GB18030,
}

// htmlMetaEncoding scans up to the first 4 KiB of an HTML document for the
// first valid <meta charset=...> or <meta http-equiv="Content-Type" ...>
// declaration and resolves non-UTF encodings via the WHATWG HTML index.
// UTF-8 and UTF-16 labels return nil so callers handle UTF-8 directly or fall
// back to recovery when bytes violate the declaration.
func htmlMetaEncoding(data []byte) encoding.Encoding {
	if len(data) > 4096 {
		data = data[:4096]
	}
	z := html.NewTokenizer(bytes.NewReader(data))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return nil
		case html.StartTagToken, html.SelfClosingTagToken:
			tagName, moreAttr := z.TagName()
			if !bytes.Equal(tagName, []byte("meta")) {
				continue
			}
			var httpEquiv, content, cs string
			for moreAttr {
				var k, v []byte
				k, v, moreAttr = z.TagAttr()
				switch string(k) {
				case "charset":
					cs = string(v)
				case "http-equiv":
					httpEquiv = string(v)
				case "content":
					content = string(v)
				}
			}
			if cs == "" && strings.EqualFold(strings.TrimSpace(httpEquiv), "content-type") {
				cleaned := strings.TrimRight(strings.TrimSpace(content), ";")
				if _, params, err := mime.ParseMediaType(cleaned); err == nil {
					cs = params["charset"]
				}
			}
			if cs == "" {
				continue
			}
			enc, err := htmlindex.Get(cs)
			if err != nil || enc == encoding.Replacement {
				continue
			}
			if enc == unicode.UTF8 {
				return nil
			}
			// Per WHATWG HTML spec, UTF-16 labels inside an ASCII-parsed <meta>
			// tag are treated as UTF-8.
			if name, _ := htmlindex.Name(enc); name == "utf-16le" || name == "utf-16be" {
				return nil
			}
			return enc
		default:
			continue
		}
	}
}
