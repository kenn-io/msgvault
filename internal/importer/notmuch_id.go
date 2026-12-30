package importer

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // notmuch names messages without a usable ID by SHA-1
	"encoding/base64"
	"encoding/hex"
	"io"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/transform"
)

const notmuchSHA1Prefix = "notmuch-sha1-"

type rawPresenceIDs struct {
	notmuchID     string
	literalID     string
	decodedHeader string
	rawHeader     string // as sent, which is how a plain listing has it
	hasHeader     bool
	isMail        bool // notmuch lists the file
}

func (r rawPresenceIDs) matches(listed MessagePresenceListing) bool {
	if r.notmuchID != "" && listed.contains(presenceKey(r.notmuchID)) {
		return true
	}
	if r.literalID != "" && listed.contains(presenceKey(r.literalID)) {
		return true
	}
	if r.decodedHeader != "" && listed.contains(presenceKey(r.decodedHeader)) {
		return true
	}
	return r.rawHeader != "" && listed.contains(presenceKey(r.rawHeader))
}

// notmuchCompressedID mirrors _notmuch_message_id_compressed (lib/database.cc)
// and _notmuch_sha1_of_string (lib/sha1.c), which hashes the ID together with
// its C string NUL terminator.
func notmuchCompressedID(id string) string {
	h := sha1.New() //nolint:gosec // notmuch uses SHA-1 for long Message-IDs
	_, _ = h.Write([]byte(id))
	_, _ = h.Write([]byte{0})
	return notmuchSHA1Prefix + hex.EncodeToString(h.Sum(nil))
}

// notmuchFileID mirrors _notmuch_sha1_of_file (lib/sha1.c) for messages with
// no Message-ID header.
func notmuchFileID(raw []byte) string {
	sum := sha1.Sum(raw) //nolint:gosec // notmuch uses SHA-1 for messages without a Message-ID
	return notmuchSHA1Prefix + hex.EncodeToString(sum[:])
}

// notmuchTakesForMail mirrors _notmuch_message_file_get_headers (lib/message-file.c),
// which ignores a file whose From, To, and Subject are all missing or empty. A
// file that starts like an mbox may be ignored too.
func notmuchTakesForMail(raw []byte) bool {
	if bytes.HasPrefix(raw, []byte("From ")) {
		return false
	}
	counts := false
	for line := range bytes.Lines(raw) {
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			break
		}
		value := line
		if !isLWSP(line[0]) {
			var name []byte
			name, value, _ = bytes.Cut(line, []byte(":"))
			switch strings.ToLower(string(bytes.TrimRight(name, " \t"))) {
			case "from", "to", "subject":
				counts = true
			default:
				counts = false
			}
		}
		if counts && len(bytes.TrimSpace(value)) > 0 {
			return true
		}
	}
	return false
}

// deriveNotmuchIDs computes the Message-ID name(s) that notmuch (via GMime)
// assigns to raw message bytes.
func deriveNotmuchIDs(raw []byte) rawPresenceIDs {
	ids := messageIDNames(raw)
	ids.isMail = notmuchTakesForMail(raw)
	return ids
}

func messageIDNames(raw []byte) rawPresenceIDs {
	headerBytes, found := rawMessageIDHeader(raw)
	if !found || len(headerBytes) == 0 {
		return rawPresenceIDs{
			notmuchID: notmuchFileID(raw),
		}
	}

	decoded := gmimeDecodeHeaderText(headerBytes)
	if decoded == "" {
		return rawPresenceIDs{
			notmuchID: notmuchFileID(raw),
		}
	}

	parsed, ok := notmuchParseMessageID(decoded)
	if !ok {
		parsed = decoded
	}

	notmuchID := parsed
	if len(notmuchID) > maxListedMessageIDBytes {
		notmuchID = notmuchCompressedID(notmuchID)
	}
	return rawPresenceIDs{
		notmuchID:     notmuchID,
		literalID:     parsed,
		decodedHeader: decoded,
		rawHeader:     string(headerBytes),
		hasHeader:     true,
	}
}

// rawMessageIDHeader extracts and unfolds the first top-level Message-ID header
// from raw MIME bytes, mirroring GMime's parser and g_mime_utils_header_unfold.
func rawMessageIDHeader(raw []byte) ([]byte, bool) {
	rest := raw
	// GMime skips a leading mbox "From " separator line when present.
	if bytes.HasPrefix(rest, []byte("From ")) {
		nl := bytes.IndexByte(rest, '\n')
		if nl < 0 {
			return nil, false
		}
		rest = rest[nl+1:]
	}

	var value []byte
	found := false

	for len(rest) > 0 {
		var line []byte
		if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
			line, rest = rest[:nl], rest[nl+1:]
		} else {
			line, rest = rest, nil
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if len(line) == 0 {
			break
		}

		if line[0] == ' ' || line[0] == '\t' {
			if found {
				value = append(value, line...)
			}
			continue
		}

		if found {
			break
		}

		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		name := bytes.TrimRight(line[:colon], " \t")
		if bytes.EqualFold(name, []byte("message-id")) {
			value = append(value, line[colon+1:]...)
			found = true
		}
	}

	if !found {
		return nil, false
	}

	// Mirror C string NUL termination and g_mime_utils_header_unfold.
	if nul := bytes.IndexByte(value, 0); nul >= 0 {
		value = value[:nul]
	}
	value = trimLWSPBytes(value)
	if bytes.IndexByte(value, '\r') >= 0 {
		value = bytes.ReplaceAll(value, []byte{'\r'}, nil)
	}
	return value, true
}

func isLWSP(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func trimLWSPBytes(b []byte) []byte {
	start := 0
	for start < len(b) && isLWSP(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isLWSP(b[end-1]) {
		end--
	}
	return b[start:end]
}

// gmimeDecodeHeaderText mirrors GMime 3's g_mime_utils_header_decode_text in
// default loose mode: RFC 2047 encoded words are decoded (even inside another
// token), and raw 8-bit words are decoded as UTF-8 when valid or ISO-8859-1
// otherwise.
func gmimeDecodeHeaderText(raw []byte) string {
	has8Bit := false
	for _, b := range raw {
		if b >= 0x80 {
			has8Bit = true
			break
		}
	}
	if !has8Bit && !bytes.Contains(raw, []byte("=?")) {
		return string(raw)
	}

	type rfc2047Token struct {
		isEncoded bool
		charset   string
		encoding  byte // 'B' or 'Q'
		payload   []byte
		raw       []byte
	}

	var tokens []rfc2047Token
	i := 0
	prevEncoded := false
	for i < len(raw) {
		lwspStart := i
		for i < len(raw) && isLWSP(raw[i]) {
			i++
		}
		lwsp := raw[lwspStart:i]
		if i >= len(raw) {
			if len(lwsp) > 0 {
				tokens = append(tokens, rfc2047Token{raw: lwsp})
			}
			break
		}

		if tok, next, ok := scanRFC2047Word(raw, i); ok {
			// RFC 2047 discards LWSP between adjacent encoded words.
			if !prevEncoded && len(lwsp) > 0 {
				tokens = append(tokens, rfc2047Token{raw: lwsp})
			}
			tokens = append(tokens, rfc2047Token{
				isEncoded: true,
				charset:   tok.charset,
				encoding:  tok.encoding,
				payload:   tok.payload,
			})
			prevEncoded = true
			i = next
			continue
		}

		if len(lwsp) > 0 {
			tokens = append(tokens, rfc2047Token{raw: lwsp})
		}
		wordStart := i
		// Advance past "=?" if scanRFC2047Word rejected it, so we make progress.
		if bytes.HasPrefix(raw[i:], []byte("=?")) {
			i += 2
		}
		for i < len(raw) && !isLWSP(raw[i]) && !bytes.HasPrefix(raw[i:], []byte("=?")) {
			i++
		}
		tokens = append(tokens, rfc2047Token{raw: raw[wordStart:i]})
		prevEncoded = false
	}

	var out strings.Builder
	out.Grow(len(raw))
	for idx := 0; idx < len(tokens); {
		tok := tokens[idx]
		if !tok.isEncoded {
			out.WriteString(decode8BitUTF8OrLatin1(tok.raw))
			idx++
			continue
		}
		// Combine runs of identically encoded words before converting charset,
		// matching GMime's rfc2047_decode_tokens.
		var decodedBytes []byte
		charset := tok.charset
		enc := tok.encoding
		for idx < len(tokens) && tokens[idx].isEncoded && tokens[idx].encoding == enc && tokens[idx].charset == charset {
			decodedBytes = append(decodedBytes, decodeRFC2047Payload(enc, tokens[idx].payload)...)
			idx++
		}
		out.WriteString(decodeCharsetToUTF8(charset, decodedBytes))
	}
	return out.String()
}

type scannedEncodedWord struct {
	charset  string
	encoding byte
	payload  []byte
}

func scanRFC2047Word(raw []byte, start int) (scannedEncodedWord, int, bool) {
	if !bytes.HasPrefix(raw[start:], []byte("=?")) {
		return scannedEncodedWord{}, 0, false
	}
	i := start + 2
	charsetStart := i
	for i < len(raw) && raw[i] != '?' {
		i++
	}
	if i+3 >= len(raw) || raw[i] != '?' || raw[i+2] != '?' {
		return scannedEncodedWord{}, 0, false
	}
	enc := raw[i+1]
	switch enc {
	case 'b', 'B':
		enc = 'B'
	case 'q', 'Q':
		enc = 'Q'
	default:
		return scannedEncodedWord{}, 0, false
	}
	charset := string(raw[charsetStart:i])
	if charset == "" {
		return scannedEncodedWord{}, 0, false
	}
	payloadStart := i + 3
	end := bytes.Index(raw[payloadStart:], []byte("?="))
	if end < 0 {
		return scannedEncodedWord{}, 0, false
	}
	payload := raw[payloadStart : payloadStart+end]
	return scannedEncodedWord{
		charset:  charset,
		encoding: enc,
		payload:  payload,
	}, payloadStart + end + 2, true
}

func decodeRFC2047Payload(enc byte, payload []byte) []byte {
	if enc == 'B' {
		// Match lenient decoding on unpadded base64 payloads.
		unpadded := bytes.TrimRight(payload, "=")
		dst := make([]byte, base64.RawStdEncoding.DecodedLen(len(unpadded)))
		n, _ := base64.RawStdEncoding.Decode(dst, unpadded)
		return dst[:n]
	}
	out := make([]byte, 0, len(payload))
	for i := 0; i < len(payload); i++ {
		switch payload[i] {
		case '_':
			out = append(out, ' ')
		case '=':
			if i+2 < len(payload) {
				if hi, ok1 := fromHex(payload[i+1]); ok1 {
					if lo, ok2 := fromHex(payload[i+2]); ok2 {
						out = append(out, hi<<4|lo)
						i += 2
						continue
					}
				}
			}
			out = append(out, '=')
		default:
			out = append(out, payload[i])
		}
	}
	return out
}

func fromHex(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func decodeCharsetToUTF8(charset string, data []byte) string {
	// Strip RFC 2231 language tag (e.g. "iso-8859-1*en").
	if star := strings.IndexByte(charset, '*'); star >= 0 {
		charset = charset[:star]
	}
	charset = strings.TrimSpace(charset)
	if strings.EqualFold(charset, "utf-8") || strings.EqualFold(charset, "utf8") {
		if utf8.Valid(data) {
			return string(data)
		}
		var sb strings.Builder
		sb.Grow(len(data))
		for len(data) > 0 {
			r, size := utf8.DecodeRune(data)
			if r == utf8.RuneError && size == 1 {
				sb.WriteByte('?')
				data = data[1:]
			} else {
				sb.WriteRune(r)
				data = data[size:]
			}
		}
		return sb.String()
	}
	if strings.EqualFold(charset, "iso-8859-1") || strings.EqualFold(charset, "latin1") || strings.EqualFold(charset, "latin-1") {
		return latin1ToUTF8(data)
	}
	enc, err := ianaindex.MIME.Encoding(charset)
	if err != nil || enc == nil {
		return decode8BitUTF8OrLatin1(data)
	}
	decoded, err := io.ReadAll(transform.NewReader(bytes.NewReader(data), enc.NewDecoder()))
	if err != nil {
		return decode8BitUTF8OrLatin1(data)
	}
	return string(decoded)
}

// decode8BitUTF8OrLatin1 mirrors GMime's g_mime_utils_decode_8bit with its
// default fallback charsets {"utf-8", "iso-8859-1"}: valid UTF-8 is kept as-is,
// otherwise each byte is mapped directly as ISO-8859-1.
func decode8BitUTF8OrLatin1(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return latin1ToUTF8(b)
}

func latin1ToUTF8(b []byte) string {
	var sb strings.Builder
	sb.Grow(len(b) * 2)
	for _, c := range b {
		sb.WriteRune(rune(c))
	}
	return sb.String()
}

func isCSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\v' || b == '\f' || b == '\r'
}

func skipSpaceAndComments(s string) string {
	i := 0
	for i < len(s) && (isCSpace(s[i]) || s[i] == '(') {
		for i < len(s) && isCSpace(s[i]) {
			i++
		}
		if i < len(s) && s[i] == '(' {
			nesting := 1
			i++
			for i < len(s) && nesting > 0 {
				switch s[i] {
				case '(':
					nesting++
				case ')':
					nesting--
				case '\\':
					if i+1 < len(s) {
						i++
					}
				}
				i++
			}
		}
	}
	return s[i:]
}

// notmuchParseMessageID mirrors _notmuch_message_id_parse in notmuch's
// lib/message-id.c.
func notmuchParseMessageID(header string) (string, bool) {
	if header == "" {
		return "", false
	}
	s := skipSpaceAndComments(header)
	lt := strings.IndexByte(s, '<')
	if lt < 0 {
		return "", false
	}
	s = skipSpaceAndComments(s[lt+1:])
	end := strings.IndexByte(s, '>')
	var body string
	if end >= 0 {
		// Mirror C: if (end > s && *end == '>') end--; if (end <= s) return NULL;
		if end <= 1 {
			return "", false
		}
		body = s[:end]
	} else {
		if len(s) == 0 {
			return "", false
		}
		body = s
	}
	// Mirror notmuch's whitespace-collapsing loop over spaces and tabs.
	b := []byte(body)
	for i := 0; i < len(b); i++ {
		if b[i] == ' ' || b[i] == '\t' {
			b = append(b[:i], b[i+1:]...)
		}
	}
	return string(b), true
}
