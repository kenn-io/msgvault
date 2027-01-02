package pst

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/rotisserie/eris"
	"go.kenn.io/msgvault/internal/textutil"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
)

// MAPI property IDs read directly from PropertyContext because go-pst's
// generated properties structs drop PtypBinary and PtypString8 (ANSI PST)
// properties and omit code pages.
const (
	propIDMessageClass            uint16 = 0x001A // PidTagMessageClass
	propIDSubject                 uint16 = 0x0037 // PidTagSubject
	propIDTransportMessageHeaders uint16 = 0x007D // PidTagTransportMessageHeaders
	propIDSenderName              uint16 = 0x0C1A // PidTagSenderName
	propIDSenderAddressType       uint16 = 0x0C1E // PidTagSenderAddressType
	propIDSenderEmailAddress      uint16 = 0x0C1F // PidTagSenderEmailAddress
	propIDDisplayBcc              uint16 = 0x0E02 // PidTagDisplayBcc
	propIDDisplayCc               uint16 = 0x0E03 // PidTagDisplayCc
	propIDDisplayTo               uint16 = 0x0E04 // PidTagDisplayTo
	propIDNormalizedSubject       uint16 = 0x0E1D // PidTagNormalizedSubject
	propIDBody                    uint16 = 0x1000 // PidTagBody
	propIDHTML                    uint16 = 0x1013 // PidTagHtml
	propIDInternetMessageID       uint16 = 0x1035 // PidTagInternetMessageId
	propIDInternetReferences      uint16 = 0x1039 // PidTagInternetReferences
	propIDInReplyToID             uint16 = 0x1042 // PidTagInReplyToId
	propIDDisplayName             uint16 = 0x3001 // PidTagDisplayName
	propIDAttachDataObject        uint16 = 0x3701 // PidTagAttachDataBinary / PidTagAttachDataObject
	propIDAttachFilename          uint16 = 0x3704 // PidTagAttachFilename
	propIDAttachMethod            uint16 = 0x3705 // PidTagAttachMethod
	propIDAttachLongFilename      uint16 = 0x3707 // PidTagAttachLongFilename
	propIDAttachPathname          uint16 = 0x3708 // PidTagAttachPathname
	propIDAttachLongPathname      uint16 = 0x370D // PidTagAttachLongPathname
	propIDAttachMimeTag           uint16 = 0x370E // PidTagAttachMimeTag
	propIDAttachContentID         uint16 = 0x3712 // PidTagAttachContentId
	propIDSmtpAddress             uint16 = 0x39FE // PidTagSmtpAddress
	propIDInternetCodepage        uint16 = 0x3FDE // PidTagInternetCodepage
	propIDMessageCodepage         uint16 = 0x3FFD // PidTagMessageCodepage
)

// ErrBodyTooLarge reports a message body property that exceeds the size limit.
var ErrBodyTooLarge = errors.New("message body exceeds size limit")

// readHTMLBody returns the message's HTML body decoded to UTF-8. Outlook
// typically stores PidTagHtml (0x1013) as PtypBinary, which go-pst drops during
// MessagePack hydration. When maxBytes > 0, binary size is checked before
// allocation; ExtractMessage checks the combined decoded body size afterward.
func readHTMLBody(msg *pstlib.Message, hydrated string, maxBytes int64) (string, error) {
	if hydrated != "" {
		return trimBody(hydrated), nil
	}
	if msg.PropertyContext == nil {
		return "", nil
	}

	reader, err := msg.PropertyContext.GetPropertyReader(propIDHTML, msg.LocalDescriptors)
	if eris.Is(err, pstlib.ErrPropertyNotFound) || eris.Is(err, pstlib.ErrPropertyNoData) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read html body property: %w", err)
	}
	switch reader.Property.Type {
	case pstlib.PropertyTypeBinary, pstlib.PropertyTypeString8:
	case pstlib.PropertyTypeString:
		return "", nil
	default:
		return "", fmt.Errorf("unsupported html body property type 0x%x", reader.Property.Type)
	}

	data, err := readPropertyBytes(reader, maxBytes)
	if err != nil || len(data) == 0 {
		return "", err
	}

	cp := htmlCodepage(msg, data)
	if reader.Property.Type == pstlib.PropertyTypeString8 {
		cp = messageCodepage(msg)
	}
	return decodeHTMLBody(data, cp), nil
}

func htmlCodepage(msg *pstlib.Message, data []byte) int32 {
	if cp := readCodepage(msg, propIDInternetCodepage); cp != 0 {
		return cp
	}
	msgCP := readCodepage(msg, propIDMessageCodepage)
	switch msgCP {
	case 1200, 1201, 50220, 50221, 50222, 52936:
		return msgCP
	}
	if !utf8.Valid(bytes.TrimRight(data, "\x00")) {
		return msgCP
	}
	return 0
}

func readPropertyBytes(reader pstlib.PropertyReader, maxBytes int64) ([]byte, error) {
	if reader.HeapOnNodeReader == nil {
		return nil, errors.New("property missing heap-on-node reader")
	}
	size := reader.Size()
	if size < 0 {
		return nil, fmt.Errorf("property has negative size %d", size)
	}
	if size == 0 {
		return nil, nil
	}
	if maxBytes > 0 && size > maxBytes {
		return nil, ErrBodyTooLarge
	}
	data := make([]byte, size)
	if _, err := reader.ReadAt(data, 0); err != nil {
		return nil, fmt.Errorf("read property bytes: %w", err)
	}
	return data, nil
}

func readCodepage(msg *pstlib.Message, propID uint16) int32 {
	if msg == nil || msg.PropertyContext == nil {
		return 0
	}
	return readCodepageFromPC(msg.PropertyContext, msg.LocalDescriptors, propID)
}

func readCodepageFromPC(pc *pstlib.PropertyContext, locals []pstlib.LocalDescriptor, propID uint16) int32 {
	if pc == nil {
		return 0
	}
	r, err := pc.GetPropertyReader(propID, locals)
	if err != nil {
		return 0
	}
	cp, err := r.GetInteger32()
	if err != nil {
		return 0
	}
	return cp
}

func messageCodepage(msg *pstlib.Message) int32 {
	if msg == nil || msg.PropertyContext == nil {
		return 0
	}
	return codepageFromPC(msg.PropertyContext, msg.LocalDescriptors)
}

func codepageFromPC(pc *pstlib.PropertyContext, locals []pstlib.LocalDescriptor) int32 {
	if cp := readCodepageFromPC(pc, locals, propIDMessageCodepage); cp != 0 {
		return cp
	}
	return readCodepageFromPC(pc, locals, propIDInternetCodepage)
}

func decodeString8(data []byte, codepage int32) string {
	data = bytes.TrimRight(data, "\x00")
	if len(data) == 0 {
		return ""
	}
	if codepage == 65001 && utf8.Valid(data) {
		return string(data)
	}
	if enc := codepageEncodings[codepage]; enc != nil {
		if decoded, err := enc.NewDecoder().Bytes(data); err == nil {
			return strings.TrimRight(string(decoded), "\x00")
		}
	}
	return textutil.EnsureUTF8(string(data))
}

func readPropertyString(reader pstlib.PropertyReader, codepage int32) (string, error) {
	switch reader.Property.Type {
	case pstlib.PropertyTypeString:
		s, err := reader.GetString()
		if err != nil {
			return "", fmt.Errorf("read unicode property 0x%x: %w", reader.Property.ID, err)
		}
		return strings.TrimRight(s, "\x00"), nil
	case pstlib.PropertyTypeString8:
		data, err := readPropertyBytes(reader, 0)
		if err != nil {
			return "", err
		}
		return decodeString8(data, codepage), nil
	default:
		return "", pstlib.ErrPropertyTypeMismatch
	}
}

func readContextString(pc *pstlib.PropertyContext, locals []pstlib.LocalDescriptor, propID uint16, codepage int32) string {
	if pc == nil {
		return ""
	}
	reader, err := pc.GetPropertyReader(propID, locals)
	if err != nil {
		return ""
	}
	s, err := readPropertyString(reader, codepage)
	if err != nil {
		return ""
	}
	return s
}

// readContextString8 reads only PtypString8 properties, used as a fallback for
// fields that go-pst already hydrates when stored as PtypString.
func readContextString8(pc *pstlib.PropertyContext, locals []pstlib.LocalDescriptor, propID uint16, codepage int32) string {
	if pc == nil {
		return ""
	}
	reader, err := pc.GetPropertyReader(propID, locals)
	if err != nil || reader.Property.Type != pstlib.PropertyTypeString8 {
		return ""
	}
	data, err := readPropertyBytes(reader, 0)
	if err != nil {
		return ""
	}
	return decodeString8(data, codepage)
}

func readBodyText(msg *pstlib.Message, hydrated string, codepage int32, maxBytes int64) (string, error) {
	if hydrated != "" {
		return hydrated, nil
	}
	if msg.PropertyContext == nil {
		return "", nil
	}
	reader, err := msg.PropertyContext.GetPropertyReader(propIDBody, msg.LocalDescriptors)
	if eris.Is(err, pstlib.ErrPropertyNotFound) || eris.Is(err, pstlib.ErrPropertyNoData) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read text body property: %w", err)
	}
	switch reader.Property.Type {
	case pstlib.PropertyTypeString8:
		data, err := readPropertyBytes(reader, maxBytes)
		if err != nil || len(data) == 0 {
			return "", err
		}
		return decodeString8(data, codepage), nil
	case pstlib.PropertyTypeString:
		return "", nil
	default:
		return "", nil
	}
}

// decodeHTMLBody converts raw PidTagHtml bytes to UTF-8 using BOM detection,
// the message's Windows code page, HTML metadata, or heuristic UTF-8 recovery.
func decodeHTMLBody(data []byte, codepage int32) string {
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}), bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		// codepageEncodings[1200] uses UseBOM, which selects and strips either UTF-16 BOM.
		codepage = 1200
	case bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}):
		if trimmed := bytes.TrimRight(data[3:], "\x00"); utf8.Valid(trimmed) {
			return string(trimmed)
		}
	}

	if enc := codepageEncodings[codepage]; enc != nil {
		if decoded, err := enc.NewDecoder().Bytes(data); err == nil {
			// Trim after decoding so UTF-16 code units ending in 0x00 (e.g. U+4E00) survive.
			return trimBody(string(decoded))
		}
	}

	if decoded, name := textutil.DecodeDeclared(bytes.TrimRight(data, "\x00"), "", true); name != "" && name != "utf-8" && name != "us-ascii" && name != "windows-1252" {
		return trimBody(decoded)
	}
	return textutil.EnsureUTF8(trimBody(string(data)))
}

func trimBody(s string) string {
	return strings.TrimRight(strings.TrimPrefix(s, "\ufeff"), "\x00")
}

// codepageEncodings maps Windows code page identifiers directly to x/text
// encodings, avoiding go-pst's incomplete CodePageIdentifierToEncoding table.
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
	28591: charmap.Windows1252, // WHATWG superset of ISO-8859-1
	28592: charmap.ISO8859_2,
	28593: charmap.ISO8859_3,
	28594: charmap.ISO8859_4,
	28595: charmap.ISO8859_5,
	28596: charmap.ISO8859_6,
	28597: charmap.ISO8859_7,
	28598: charmap.ISO8859_8,
	28599: charmap.Windows1254, // WHATWG superset of ISO-8859-9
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
