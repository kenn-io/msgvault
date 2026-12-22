package synctechsms

import (
	"bufio"
	"bytes"
	"io"
	"strconv"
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
	data, _ := r.Peek(offset + len(prefix) + 8)
	data = data[offset:]
	if !bytes.HasPrefix(data, []byte(prefix)) {
		return 0, 0
	}
	end := bytes.IndexByte(data, ';')
	if end < 0 {
		return 0, 0
	}
	digits := data[len(prefix):end]
	base := 10
	if len(digits) > 0 && digits[0] == 'x' {
		digits = digits[1:]
		base = 16
	}
	value, err := strconv.ParseUint(string(digits), base, 16)
	if err != nil {
		return 0, 0
	}
	return rune(value), end + 1
}
