package synctechsms

import (
	"bufio"
	"bytes"
	"io"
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
	if err != nil || b != '&' {
		return b, err
	}
	first, n := r.reference(0)
	if !utf16.IsSurrogate(first) {
		return b, nil
	}
	if first < 0xdc00 {
		second, m := r.reference(n)
		if joined := utf16.DecodeRune(first, second); joined != utf8.RuneError {
			_, _ = r.Discard(n + m)
			encoded := string(joined)
			r.pending = encoded[1:]
			return encoded[0], nil
		}
	}
	r.unpaired++
	return b, nil // Leave the lone reference for encoding/xml to replace.
}

func (r *surrogateReader) reference(offset int) (rune, int) {
	prefix := "#"
	if offset > 0 {
		prefix = "&#"
	}
	start := offset + len(prefix)
	if start > r.Size() {
		r.Reader = bufio.NewReaderSize(r.Reader, 2*r.Size())
	}
	data, _ := r.Peek(start)
	if !bytes.HasPrefix(data[offset:], []byte(prefix)) {
		return 0, 0
	}
	base := 10
	for end := start; ; end++ {
		if end == r.Size() {
			r.Reader = bufio.NewReaderSize(r.Reader, 2*r.Size())
		}
		data, err := r.Peek(end + 1)
		if err != nil {
			return 0, 0
		}
		b := data[end]
		if end == start && b == 'x' && base == 10 {
			base = 16
			start++
			continue
		}
		if b == ';' {
			digits := data[start:end]
			value, err := strconv.ParseUint(string(digits), base, 16)
			if err != nil {
				return 0, 0
			}
			return rune(value), end + 1 - offset
		}
		if !(b >= '0' && b <= '9' || base == 16 && (b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F')) {
			return 0, 0
		}
	}
}

// Older imports hashed one replacement character per UTF-16 code unit.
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
