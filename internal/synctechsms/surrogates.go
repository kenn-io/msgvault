package synctechsms

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json/v2"
	"encoding/xml"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// encoding/xml reads one byte at a time from an io.ByteReader. Join
// adjacent UTF-16 references before it replaces each half with U+FFFD.
type surrogateReader struct {
	*bufio.Reader

	pending  string
	unpaired int
	// joined has one entry per character above U+FFFF read for the current
	// token: true when it came from a pair of references.
	joined []bool
}

func newSurrogateReader(r io.Reader) *surrogateReader {
	return &surrogateReader{Reader: bufio.NewReader(r)}
}

func (r *surrogateReader) ReadByte() (byte, error) {
	if len(r.pending) > 0 {
		b := r.pending[0]
		r.pending = r.pending[1:]
		return b, nil
	}
	b, err := r.Reader.ReadByte()
	if err == nil && b >= 0xf0 { // first byte of a literal character above U+FFFF
		r.joined = append(r.joined, false)
	}
	if err != nil || b != '&' {
		return b, err //nolint:wrapcheck // the XML decoder compares io.EOF directly
	}
	if joined := r.joinPair(); joined != "" {
		r.pending = joined[1:]
		return joined[0], nil
	}
	return b, nil // Leave a lone reference for encoding/xml to replace.
}

// joinPair looks at the reference after an "&". For a pair of UTF-16
// references it consumes both and returns the character they encode.
func (r *surrogateReader) joinPair() string {
	data, _ := r.Peek(len("#x10FFFF;&#x10FFFF;"))
	first, n := reference(data)
	if first > 0xffff {
		r.joined = append(r.joined, false)
	}
	if !utf16.IsSurrogate(first) {
		return ""
	}
	if first < 0xdc00 && bytes.HasPrefix(data[n:], []byte("&")) {
		second, m := reference(data[n+1:])
		if joined := utf16.DecodeRune(first, second); joined != utf8.RuneError {
			_, _ = r.Discard(n + 1 + m)
			r.joined = append(r.joined, true)
			return string(joined)
		}
	}
	r.unpaired++
	return ""
}

// reference parses the numeric character reference that follows an "&" and
// returns its value and length, or zeros when data does not start with one.
func reference(data []byte) (rune, int) {
	end := bytes.IndexByte(data, ';')
	if end < 1 || data[0] != '#' {
		return 0, 0
	}
	digits, base := data[1:end], 10
	if hex, ok := bytes.CutPrefix(digits, []byte("x")); ok {
		digits, base = hex, 16
	}
	value, err := strconv.ParseUint(string(digits), base, 32)
	if err != nil || value > utf8.MaxRune {
		return 0, 0
	}
	return rune(value), end + 1
}

// oldName prefixes an attribute holding a value as older imports read it. XML
// names cannot contain NUL, so no backup attribute collides.
const oldName = "\x00"

// backupDecoder appends to each element the attributes older imports read
// differently.
type backupDecoder struct {
	*xml.Decoder

	src *surrogateReader
}

func newBackupDecoder(src *surrogateReader) *backupDecoder {
	return &backupDecoder{Decoder: xml.NewDecoder(src), src: src}
}

func (d *backupDecoder) Token() (xml.Token, error) {
	token, err := d.Decoder.Token()
	if start, ok := token.(xml.StartElement); ok {
		start.Attr = append(start.Attr, oldAttrs(start.Attr, d.src.joined)...)
		token = start
	}
	d.src.joined = d.src.joined[:0]
	return token, err //nolint:wrapcheck // callers compare io.EOF and add context
}

// oldAttrs writes each character joined from a pair of references as the two
// replacement characters older imports stored.
func oldAttrs(attrs []xml.Attr, joined []bool) []xml.Attr {
	var old []xml.Attr
	for _, a := range attrs {
		var out strings.Builder
		for _, ch := range a.Value {
			wasJoined := false
			if ch > 0xffff && len(joined) > 0 {
				wasJoined, joined = joined[0], joined[1:]
			}
			if wasJoined {
				out.WriteString("\ufffd\ufffd")
			} else {
				out.WriteRune(ch)
			}
		}
		if out.String() != a.Value {
			old = append(old, xml.Attr{Name: xml.Name{Local: oldName + a.Name.Local}, Value: out.String()})
		}
	}
	return old
}

// sourceAttrs leaves out the attributes backupDecoder appended.
func sourceAttrs(start xml.StartElement) []xml.Attr {
	for i, a := range start.Attr {
		if strings.HasPrefix(a.Name.Local, oldName) {
			return start.Attr[:i]
		}
	}
	return start.Attr
}

func (s SMS) withOld(start xml.StartElement) SMS {
	s.oldBody = attr(start, oldName+"body")
	return s
}

func (p MMSPart) withOld(start xml.StartElement) MMSPart {
	p.oldText = attr(start, oldName+"text")
	return p
}

// oldPartsText is the MMS source ID text as older imports read it.
func oldPartsText(m MMS) string {
	m.Parts = slices.Clone(m.Parts)
	for i, p := range m.Parts {
		m.Parts[i].Text.String = cmp.Or(p.oldText, p.Text.String)
	}
	return mmsPartsText(m, true)
}

// holdsText reports whether an archived MMS may be claimed: its parts hold one
// of texts, or its raw record cannot be read.
func holdsText(raw []byte, texts ...string) bool {
	var stored MMS
	return json.Unmarshal(raw, &stored) != nil || slices.Contains(texts, mmsPartsText(stored, true))
}

// oldKeyText is the text to look up an older import's key by. recorded is the
// text as the parser says older imports read it; current means it recorded none.
func oldKeyText(recorded, current string) string {
	if recorded != current {
		return recorded
	}
	return legacySurrogateText(current)
}

// A backup may now write literally an emoji that an earlier one wrote as a pair
// of references, so every character above U+FFFF counts as one an older import
// broke into two.
func legacySurrogateText(text string) string {
	var out strings.Builder
	start := 0
	for pos, ch := range text {
		if ch > 0xffff {
			out.WriteString(text[start:pos])
			out.WriteString("��")
			start = pos + utf8.RuneLen(ch)
		}
	}
	if start == 0 {
		return text
	}
	out.WriteString(text[start:])
	return out.String()
}
