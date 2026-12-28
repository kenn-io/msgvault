package synctechsms

import (
	"bufio"
	"bytes"
	"io"
	"regexp"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// encoding/xml reads one byte at a time from an io.ByteReader. Join
// adjacent UTF-16 references before it replaces each half with U+FFFD, and
// replace control characters, which would make it refuse the rest of the file.
type surrogateReader struct {
	*bufio.Reader

	pending  string
	unpaired int // characters the backup already broke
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
	if err == nil && !xmlAllows(rune(b)) {
		r.unpaired++
		r.pending = "\ufffd"[1:]
		return "\ufffd"[0], nil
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
// references it consumes both and returns the character they encode. For a
// character that XML does not allow it returns U+FFFD.
func (r *surrogateReader) joinPair() string {
	data, _ := r.Peek(len("#x10FFFF;&#x10FFFF;"))
	first, n := reference(data)
	if n > 0 && !xmlAllows(first) {
		_, _ = r.Discard(n)
		r.unpaired++
		return "\ufffd"
	}
	if !utf16.IsSurrogate(first) {
		return ""
	}
	if first < 0xdc00 && bytes.HasPrefix(data[n:], []byte("&")) {
		second, m := reference(data[n+1:])
		if joined := utf16.DecodeRune(first, second); joined != utf8.RuneError {
			_, _ = r.Discard(n + 1 + m)

			return string(joined)
		}
	}
	r.unpaired++
	return ""
}

// xmlAllows reports whether an XML document can contain c. Surrogates count as
// allowed, because joinPair handles them.
func xmlAllows(c rune) bool {
	return c >= 0x20 && c != 0xfffe && c != 0xffff || c == '\t' || c == '\n' || c == '\r'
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

var supplementary = regexp.MustCompile(`[\x{10000}-\x{10FFFF}]`)

// A backup may now write literally an emoji that an earlier one wrote as a pair
// of references, so every character above U+FFFF counts as one an older import
// broke into two.
func legacySurrogateText(text string) string {
	return supplementary.ReplaceAllLiteralString(text, "\ufffd\ufffd")
}
