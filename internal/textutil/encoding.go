// Package textutil provides text manipulation and encoding utilities.
package textutil

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gogs/chardet"
	"go.kenn.io/kit/textdecode"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
)

// IsNonASCIIUTF8 distinguishes UTF-8 text from ASCII escape encodings.
func IsNonASCIIUTF8(data []byte) bool {
	return utf8.Valid(data) && utf8.RuneCount(data) < len(data)
}

// DecodeDeclared returns UTF-8 text and its declared encoding, or two empty
// strings when the caller should fall back to charset detection.
func DecodeDeclared(data []byte, label string, isHTML bool) (string, string) {
	if IsNonASCIIUTF8(data) {
		return string(data), "utf-8"
	}
	if suffix, ok := strings.CutPrefix(strings.ToLower(label), "cp-"); ok {
		if n, err := strconv.Atoi(suffix); err == nil && n >= 28591 && n <= 28606 {
			label = "iso-8859-" + strconv.Itoa(n-28590)
		}
	}
	reader, name, err := textdecode.NewReader(context.Background(), bytes.NewReader(data), label, isHTML)
	if err != nil || name == "" {
		return "", ""
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		return "", ""
	}
	return string(decoded), name
}

// WithoutUTF8BOM removes a leading UTF-8 BOM before parsing bytes.
func WithoutUTF8BOM(reader io.Reader) io.Reader {
	buffered := bufio.NewReader(reader)
	if prefix, err := buffered.Peek(3); err == nil && string(prefix) == "\ufeff" {
		_, _ = buffered.Discard(3)
	}
	return buffered
}

// EnsureUTF8 ensures a string is valid UTF-8.
// If already valid UTF-8, returns as-is.
// Otherwise attempts charset detection and conversion.
// Falls back to replacing invalid bytes with replacement character.
func EnsureUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}

	// Try charset detection and conversion
	data := []byte(s)

	// Try automatic charset detection (works better on longer samples,
	// but we try it even for short strings with lower confidence threshold)
	minConfidence := 30 // Lower threshold for shorter strings
	if len(data) > 50 {
		minConfidence = 50 // Higher threshold for longer strings
	}

	detector := chardet.NewTextDetector()
	result, err := detector.DetectBest(data)
	if err == nil && result.Confidence >= minConfidence {
		if enc := GetEncodingByName(result.Charset); enc != nil {
			decoded, err := enc.NewDecoder().Bytes(data)
			if err == nil && utf8.Valid(decoded) {
				return string(decoded)
			}
		}
	}

	// Try common encodings in order of likelihood for email content.
	// Single-byte encodings first (Windows-1252/Latin-1 are most common in Western emails),
	// then multi-byte Asian encodings.
	encodings := []encoding.Encoding{
		charmap.Windows1252,     // Smart quotes, dashes common in Windows emails
		charmap.ISO8859_1,       // Latin-1 (Western European)
		charmap.ISO8859_15,      // Latin-9 (Western European with Euro)
		japanese.ShiftJIS,       // Japanese
		japanese.EUCJP,          // Japanese
		korean.EUCKR,            // Korean
		simplifiedchinese.GBK,   // Simplified Chinese
		traditionalchinese.Big5, // Traditional Chinese
	}

	for _, enc := range encodings {
		decoded, err := enc.NewDecoder().Bytes(data)
		if err == nil && utf8.Valid(decoded) {
			return string(decoded)
		}
	}

	// Last resort: replace invalid bytes
	return SanitizeUTF8(s)
}

// SanitizeUTF8 replaces invalid UTF-8 bytes with replacement character.
func SanitizeUTF8(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			sb.WriteRune('\ufffd')
			i++
		} else {
			sb.WriteRune(r)
			i += size
		}
	}
	return sb.String()
}

// ReplaceNUL replaces U+0000 with U+FFFD in display/search projections, so both
// backends represent a character that PostgreSQL TEXT cannot store the same way.
// It does not repair invalid UTF-8. Never apply this lossy conversion to identity
// keys or original payload bytes.
func ReplaceNUL(s string) string {
	return strings.ReplaceAll(s, "\x00", "\ufffd")
}

// GetEncodingByName returns an encoding for the given IANA charset name.
func GetEncodingByName(name string) encoding.Encoding {
	switch name {
	case "windows-1252", "CP1252", "cp1252":
		return charmap.Windows1252
	case "ISO-8859-1", "iso-8859-1", "latin1", "latin-1":
		return charmap.ISO8859_1
	case "ISO-8859-15", "iso-8859-15", "latin9":
		return charmap.ISO8859_15
	case "ISO-8859-2", "iso-8859-2", "latin2":
		return charmap.ISO8859_2
	case "Shift_JIS", "shift_jis", "shift-jis", "sjis":
		return japanese.ShiftJIS
	case "EUC-JP", "euc-jp", "eucjp":
		return japanese.EUCJP
	case "ISO-2022-JP", "iso-2022-jp":
		return japanese.ISO2022JP
	case "EUC-KR", "euc-kr", "euckr":
		return korean.EUCKR
	case "GB2312", "gb2312", "GBK", "gbk":
		return simplifiedchinese.GBK
	case "GB18030", "gb18030":
		return simplifiedchinese.GB18030
	case "Big5", "big5", "big-5":
		return traditionalchinese.Big5
	case "KOI8-R", "koi8-r":
		return charmap.KOI8R
	case "KOI8-U", "koi8-u":
		return charmap.KOI8U
	default:
		return nil
	}
}

// TruncateRunes truncates a string to maxRunes runes (not bytes), adding "..." if truncated.
// This is UTF-8 safe and won't split multi-byte characters.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

// PrefixRunes returns the first n runes of s, or s when it is shorter, with no suffix.
func PrefixRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

// PrefixBytes returns the longest prefix of s that fits in maxBytes without
// splitting a UTF-8 sequence, or s when it already fits.
func PrefixBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// FirstLine returns the first line of a string, capped at 200 runes.
// Useful for extracting clean error messages from multi-line outputs
// where the first line itself may be excessively long (e.g. enmime
// includes malformed MIME content in its error messages).
func FirstLine(s string) string {
	s = strings.TrimLeft(s, "\r\n")
	if idx := strings.Index(s, "\n"); idx >= 0 {
		s = s[:idx]
	}
	return TruncateRunes(s, 200)
}

// SanitizeTerminal strips ANSI escape sequences and C0/C1 control characters
// from a string, preventing terminal injection via untrusted data (e.g.,
// WhatsApp chat names, message snippets). Preserves printable characters
// and tabs. Replaces \r and \n with spaces to prevent line overwrite/break
// attacks in single-line contexts (TUI rows, progress output).
//
// C1 control characters (U+0080–U+009F) are checked on the decoded rune, not
// the raw leading byte, so that UTF-8 encoded C1 chars (e.g., U+009B CSI
// encoded as 0xC2 0x9B) are correctly stripped.
func SanitizeTerminal(s string) string {
	return sanitizeTerminal(s, false)
}

// SanitizeTerminalMultiline strips ANSI escape sequences and C0/C1 control
// characters while preserving line feeds. Carriage returns are discarded so
// untrusted text cannot overwrite terminal output, and CRLF is normalized to
// LF. Use SanitizeTerminal for single-line terminal output.
func SanitizeTerminalMultiline(s string) string {
	return sanitizeTerminal(s, true)
}

func sanitizeTerminal(s string, multiline bool) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		c := s[i]
		// Strip ESC-initiated sequences (CSI, OSC, etc.).
		if c == 0x1b && i+1 < len(s) {
			next := s[i+1]
			switch next {
			case '[': // CSI sequence: ESC [ ... <final byte 0x40-0x7E>
				i += 2
				for i < len(s) && (s[i] < 0x40 || s[i] > 0x7E) {
					i++
				}
				if i < len(s) {
					i++ // skip final byte
				}
				continue
			case ']': // OSC sequence: ESC ] ... (ST or BEL)
				i += 2
				for i < len(s) {
					if s[i] == 0x07 { // BEL terminates OSC
						i++
						break
					}
					if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' { // ST terminates OSC
						i += 2
						break
					}
					i++
				}
				continue
			default: // Other ESC sequences (2-byte): skip both
				i += 2
				continue
			}
		}

		// Decode the full rune so we can check C1 control characters that
		// span multiple bytes in UTF-8 (e.g., U+009B is 0xC2 0x9B).
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			// Invalid UTF-8 byte — skip it.
			i++
			continue
		}

		// Allow tab. Multiline output keeps LF but always discards CR so an
		// untrusted value cannot return the cursor to the start of a line.
		if r == '\t' {
			b.WriteRune(r)
			i += size
			continue
		}
		if r == '\n' {
			if multiline {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
			i += size
			continue
		}
		if r == '\r' {
			if !multiline {
				// Replace with space to preserve word boundaries.
				b.WriteByte(' ')
			}
			i += size
			continue
		}
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			i += size
			continue
		}

		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

// RuneSlice returns s from rune startRune up to endRune, and false when that
// range is empty or falls outside s.
func RuneSlice(s string, startRune, endRune int) (string, bool) {
	startByte, endByte, ok := RuneByteRange(s, startRune, endRune)
	if !ok {
		return "", false
	}
	return s[startByte:endByte], true
}

// RuneByteRange converts a rune range of s to byte offsets.
func RuneByteRange(s string, startRune, endRune int) (int, int, bool) {
	if s == "" || startRune < 0 || endRune <= startRune {
		return 0, 0, false
	}
	startByte := -1
	runeIndex := 0
	for byteOffset := range s {
		if runeIndex == startRune {
			startByte = byteOffset
		}
		if runeIndex == endRune {
			return startByte, byteOffset, startByte >= 0
		}
		runeIndex++
	}
	if runeIndex == endRune && startByte >= 0 {
		return startByte, len(s), true
	}
	return 0, 0, false
}

// SnippetFromBody returns a body preview of up to 200 runes.
func SnippetFromBody(body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	line := FirstLine(body)
	return TruncateRunes(line, 200)
}
