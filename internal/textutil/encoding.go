// Package textutil provides text manipulation and encoding utilities.
package textutil

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/clipperhouse/uax29/v2/graphemes"
	"github.com/gogs/chardet"
	"go.kenn.io/kit/textcut"
	"go.kenn.io/kit/textdecode"
	"go.kenn.io/kit/tui/termtext"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
)

// IsNonASCIIUTF8 distinguishes UTF-8 text from ASCII escape encodings and NUL-padded text.
func IsNonASCIIUTF8(data []byte) bool {
	return bytes.IndexByte(data, 0) < 0 && utf8.Valid(data) && utf8.RuneCount(data) < len(data)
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
	case "windows-1252", "CP1252", "cp1252",
		"ISO-8859-1", "iso-8859-1", "latin1", "latin-1": // WHATWG superset of ISO-8859-1
		return charmap.Windows1252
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
// It never splits a letter or emoji.
func TruncateRunes(s string, maxRunes int) string {
	prefix := textcut.PrefixRunes(s, maxRunes)
	if len(prefix) == len(s) || maxRunes <= 3 {
		return prefix
	}
	return textcut.PrefixRunes(s, maxRunes-3) + "..."
}

// CharStart returns the byte offset where the character holding byte i of s
// begins, so a cut there splits no letter or emoji.
func CharStart(s string, i int) int {
	i = max(0, min(i, len(s)))
	from := i
	for from > 0 && !surelyBetweenCharacters(s, from) {
		from--
	}
	return from + len(textcut.PrefixBytes(s[from:], i-from))
}

// surelyBetweenCharacters reports whether byte i follows a line break or sits
// between two code points that stand alone, other than CR LF, where a character
// always ends. The lead byte test skips code points below U+2000 without
// decoding them.
func surelyBetweenCharacters(s string, i int) bool {
	return s[i-1] == '\n' || i < len(s) && (s[i] < utf8.RuneSelf || s[i] >= 0xE2) && standsAlone(utf8.DecodeRuneInString(s[i:])) &&
		standsAlone(utf8.DecodeLastRuneInString(s[:i])) && !strings.HasPrefix(s[i-1:], "\r\n")
}

// standsAlone reports whether r is ASCII, Han, kana, or a precomposed Hangul
// syllable, none of which joins another of them. The marks in those scripts do.
func standsAlone(r rune, _ int) bool {
	return r < utf8.RuneSelf || r >= 0xAC00 && r <= 0xD7A3 ||
		r >= 0x2E80 && unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana) && !unicode.IsMark(r)
}

// NextCharStart returns i when a character begins there, and otherwise where
// the character holding byte i ends.
func NextCharStart(s string, i int) int {
	i = max(0, min(i, len(s)))
	whole := CharStart(s, i)
	if whole == i {
		return i
	}
	character := graphemes.FromString(s[whole:])
	character.Next()
	return whole + character.End()
}

// WindowStart returns where a window of size bytes asked for at start begins:
// at the character start falls inside, or at start's next code point when the
// window cannot hold that character.
func WindowStart(s string, start, size int) int {
	start = max(0, min(start, len(s)))
	whole := CharStart(s, start)
	if textcut.PrefixBytes(s[whole:], size) != "" {
		return whole
	}
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return start
}

// MatchWindow returns the byte offsets of up to size bytes of s centered on the
// termLen bytes matched at pos, starting no later than the matched character.
// moved reports that a character boundary shifted the start off center.
func MatchWindow(s string, pos, termLen, size int) (start, end int, moved bool) {
	centered := max(0, min(pos-(size-min(NextCharStart(s, pos+termLen)-pos, size))/2, len(s)-size))
	start = min(WindowStart(s, pos, size), NextCharStart(s, centered))
	return start, min(len(s), start+size), start != centered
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

// SanitizeTerminal keeps tabs but replaces each line break with a space.
func SanitizeTerminal(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.ReplaceAll(SanitizeTerminalMultiline(s), "\n", " ")
}

// SanitizeTerminalMultiline preserves tabs and line feeds, dropping invalid
// bytes and carriage returns along with terminal escapes and direction controls.
func SanitizeTerminalMultiline(s string) string {
	return termtext.SanitizeBlock(stripOSC(strings.ToValidUTF8(s, "")))
}

// StripImportControlsLine flattens line breaks while keeping Unicode formatting.
func StripImportControlsLine(s string) string {
	return StripImportControls(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
}

var importEscapePrefixes = strings.NewReplacer("\x1bP", "", "\x1b_", "", "\x1bX", "", "\x1b^", "")

var oscSequence = regexp.MustCompile(`(?s)\x1b\].*?(?:\x07|\x1b\\|\x{9c}|\z)`)

// Strip OSC strings before termtext can mistake a UTF-8 continuation byte for ST.
func stripOSC(s string) string {
	if !strings.Contains(s, "\x1b]") {
		return s
	}
	return oscSequence.ReplaceAllString(s, "")
}

// StripImportControls keeps Unicode formatting in archived text and match keys.
func StripImportControls(s string) string {
	s = importEscapePrefixes.Replace(strings.ToValidUTF8(s, ""))
	s = stripOSC(s)
	return strings.Map(func(r rune) rune {
		if r != '\t' && r != '\n' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, termtext.StripANSI(s))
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
