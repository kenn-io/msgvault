// Package mime provides MIME message parsing using enmime.
package mime

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	stdmime "mime"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/jhillyerd/enmime/v2"
	"go.kenn.io/kit/htmltext"
	"go.kenn.io/msgvault/internal/textutil"
	xhtml "golang.org/x/net/html"
	"golang.org/x/text/encoding/charmap"
)

const (
	defaultContentType     = "text/plain"
	fallbackContentType    = "application/octet-stream"
	malformedContentType   = "application/x-msgvault-malformed"
	maxRecoveryHeaderBytes = 256 * 1024
	recoveryBodyPrefix     = "[MIME parsing failed: "
	recoveryBodySuffix     = "]\n\nRaw MIME data is preserved in message_raw table."
)

// DecoderVersion invalidates saved inconclusive attachment repair outcomes.
// Bump it on any msgvault parser change or enmime upgrade; older builds ignore higher versions.
const DecoderVersion = 7

var utf8BOM = []byte{0xef, 0xbb, 0xbf}

var envelopeParser = enmime.NewParser(
	enmime.DisableTextConversion(true),
	enmime.SetCustomParseMediaType(parseMediaTypeLenient),
)

// Message represents a parsed email message.
type Message struct {
	Subject string
	Date    time.Time
	// RawDateHeader holds the unparsed Date header even when Date could not
	// be resolved, so callers can distinguish a missing header from one that
	// failed to parse.
	RawDateHeader   string
	ReceivedDates   []time.Time
	From            []Address
	Sender          []Address
	To              []Address
	Cc              []Address
	Bcc             []Address
	ReplyTo         []Address
	MessageID       string
	InReplyTo       string
	ListID          string
	AutoSubmitted   string
	AutoRespond     string
	XAutoreply      string
	Precedence      string
	ListUnsubscribe bool
	// AuthenticationResults is the topmost header of that name. The receiving
	// server adds it, if it adds one at all.
	AuthenticationResults string
	HasCalendarPart       bool
	HasReactionPart       bool
	IsReadReceipt         bool
	References            []string
	BodyText              string
	BodyHTML              string
	TextParts             []Attachment // text that isn't a named file, in the order it was written
	CalendarParts         []CalendarPart
	Attachments           []Attachment
	Errors                []string // Non-fatal parsing errors
	Incomplete            bool     // The parser reports that some message content was lost.
}

// CalendarPart is decoded calendar evidence from a physical MIME part.
type CalendarPart struct {
	Content []byte
	Method  string
}

// Address represents an email address with optional display name.
type Address struct {
	Name   string
	Email  string
	Domain string // Extracted from email for aggregation
}

// Attachment represents a file attachment or inline part.
type Attachment struct {
	Filename    string
	ContentType string
	ContentID   string
	Disposition string
	PartKey     string
	Size        int
	ContentHash string // SHA-256 of content
	Content     []byte
	IsInline    bool
	// IsApplePlaceholder marks a part whose body Apple Mail keeps in a sibling
	// cache file. Its empty Content is unavailable data, not a zero-byte file.
	IsApplePlaceholder bool
}

// Parse parses raw MIME data into textual projections and binary attachments.
// NUL becomes U+FFFD in display/search text. Identity evidence, original bytes
// and attachment contents are unchanged; new writes use OmitNULIdentities.
func Parse(raw []byte) (*Message, error) {
	return parse(raw, nil)
}

func parse(raw []byte, inspect func(*enmime.Part)) (*Message, error) {
	raw = bytes.TrimPrefix(raw, utf8BOM)
	root, err := envelopeParser.ReadParts(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("read MIME envelope: Failed to ReadParts: %w", err)
	}
	calendars := restoreDeclaredCharset(raw, root)
	normalizeISO88591Headers(root)
	normalizeMalformedContentTypes(root)
	restoreBase64Footers(raw, root)

	env, err := envelopeFromPart(root)
	if err != nil {
		return nil, err
	}
	if err := env.GatherNestedErrors(); err != nil {
		return nil, fmt.Errorf("read MIME envelope: gather nested errors: %w", err)
	}

	msg := &Message{
		Subject:         env.GetHeader("Subject"),
		MessageID:       env.GetHeader("Message-ID"),
		InReplyTo:       env.GetHeader("In-Reply-To"),
		ListID:          NormalizeListID(env.GetHeader("List-Id")),
		BodyText:        env.Text,
		BodyHTML:        env.HTML,
		AutoSubmitted:   env.GetHeader("Auto-Submitted"),
		AutoRespond:     env.GetHeader("X-Autorespond"),
		XAutoreply:      env.GetHeader("X-Autoreply"),
		Precedence:      env.GetHeader("Precedence"),
		ListUnsubscribe: len(env.GetHeaderValues("List-Unsubscribe")) > 0,
		HasCalendarPart: hasCalendarPart(root),
		HasReactionPart: hasReactionPart(root),
		IsReadReceipt:   isReadReceipt(root),
	}

	if msg.BodyText == "" && msg.BodyHTML != "" {
		msg.BodyText = HTMLBodyText(msg.BodyHTML)
	}

	// Parse date
	if dateStr := env.GetHeader("Date"); dateStr != "" {
		msg.RawDateHeader = dateStr
		if t := parseDate(dateStr); !t.IsZero() {
			msg.Date = t
		}
	}
	msg.ReceivedDates = ParseReceivedChain(env.GetHeaderValues("Received"))

	// Parse addresses using enmime's AddressList (handles edge cases better)
	msg.From = parseAddressList(env, "From")
	msg.Sender = parseAddressList(env, "Sender")
	msg.To = parseAddressList(env, "To")
	msg.Cc = parseAddressList(env, "Cc")
	msg.Bcc = parseAddressList(env, "Bcc")
	msg.ReplyTo = parseAddressList(env, "Reply-To")
	msg.AuthenticationResults = env.GetHeader("Authentication-Results")

	// Parse References header
	if refs := env.GetHeader("References"); refs != "" {
		msg.References = parseReferences(refs)
	}

	msg.Attachments = collectAttachments(env)
	for _, p := range root.DepthMatchAll(func(p *enmime.Part) bool { return isBodyPart(p) || p.Parent == nil && p.FirstChild == nil }) {
		msg.TextParts = append(msg.TextParts, makeAttachment(p, false))
	}
	msg.CalendarParts = calendarParts(root, calendars)

	// Collect any parsing errors
	for _, e := range env.Errors {
		msg.Errors = append(msg.Errors, e.Error())
		msg.Incomplete = msg.Incomplete || e.Severe
	}

	if inspect != nil {
		inspect(root)
	}
	msg.normalizeText()
	return msg, nil
}

// ParseWithRecovery parses a message and salvages its top-level headers when
// malformed MIME structure prevents full envelope parsing. A narrowly recognized
// legacy CSV framing defect is retried on a copy before falling back to headers.
func ParseWithRecovery(raw []byte, fallbackSubject string) (*Message, error) {
	return parseWithRecovery(raw, fallbackSubject, nil)
}

func parseWithRecovery(raw []byte, fallbackSubject string, inspect func(*enmime.Part)) (*Message, error) {
	msg, err := parse(raw, inspect)
	if err == nil {
		return msg, nil
	}

	if recovered := recoverLegacyCSV(raw); recovered != nil {
		// Repaired framing must not be exposed as original raw-part evidence.
		return recovered, nil
	}

	msg = salvageHeaders(raw)
	msg.Incomplete = true
	if msg.Subject == "" {
		msg.Subject = fallbackSubject
	}
	errMsg, _, _ := strings.Cut(err.Error(), "\n")
	msg.BodyText = recoveryBodyPrefix + errMsg + recoveryBodySuffix
	msg.normalizeText()
	return msg, err
}

// IsRecoveryPlaceholder reports whether a stored body matches the diagnostic
// that ParseWithRecovery writes when it can salvage only the headers.
func IsRecoveryPlaceholder(body string) bool {
	return strings.HasPrefix(body, recoveryBodyPrefix) && strings.HasSuffix(body, recoveryBodySuffix)
}

func salvageHeaders(raw []byte) *Message {
	headers := tokenizeHeaders(raw)
	msg := &Message{
		Subject:         decodeHeader(firstHeader(headers, "subject")),
		ReceivedDates:   ParseReceivedChain(headers["received"]),
		MessageID:       strings.ToValidUTF8(firstHeader(headers, "message-id"), "\uFFFD"),
		InReplyTo:       strings.ToValidUTF8(firstHeader(headers, "in-reply-to"), "\uFFFD"),
		ListID:          NormalizeListID(firstHeader(headers, "list-id")),
		AutoSubmitted:   firstHeader(headers, "auto-submitted"),
		AutoRespond:     firstHeader(headers, "x-autorespond"),
		XAutoreply:      firstHeader(headers, "x-autoreply"),
		Precedence:      firstHeader(headers, "precedence"),
		ListUnsubscribe: len(headers["list-unsubscribe"]) > 0,

		AuthenticationResults: firstHeader(headers, "authentication-results"),
	}

	if dateHeader := firstHeader(headers, "date"); dateHeader != "" {
		msg.RawDateHeader = dateHeader
		msg.Date = parseDate(dateHeader)
	}
	msg.From = parseSalvagedAddressList(joinHeaders(headers, "from"))
	msg.Sender = parseSalvagedAddressList(joinHeaders(headers, "sender"))
	msg.To = parseSalvagedAddressList(joinHeaders(headers, "to"))
	msg.Cc = parseSalvagedAddressList(joinHeaders(headers, "cc"))
	msg.Bcc = parseSalvagedAddressList(joinHeaders(headers, "bcc"))
	msg.ReplyTo = parseSalvagedAddressList(joinHeaders(headers, "reply-to"))
	msg.References = parseReferences(strings.ToValidUTF8(
		firstHeader(headers, "references"), "\uFFFD",
	))
	return msg
}

func tokenizeHeaders(raw []byte) map[string][]string {
	raw = bytes.TrimPrefix(raw, utf8BOM)
	truncated := len(raw) > maxRecoveryHeaderBytes
	if truncated {
		raw = raw[:maxRecoveryHeaderBytes]
	}

	type header struct {
		name  string
		value []byte
	}

	var parsed []header
	current := -1
	for len(raw) > 0 {
		lineEnd := bytes.IndexByte(raw, '\n')
		var line []byte
		if lineEnd < 0 {
			if truncated {
				break
			}
			line, raw = raw, nil
		} else {
			line, raw = raw[:lineEnd], raw[lineEnd+1:]
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if len(bytes.TrimSpace(line)) == 0 {
			break
		}

		if line[0] == ' ' || line[0] == '\t' {
			if current >= 0 {
				parsed[current].value = append(parsed[current].value, ' ')
				parsed[current].value = append(parsed[current].value, bytes.TrimSpace(line)...)
			}
			continue
		}

		colon := bytes.IndexByte(line, ':')
		if colon <= 0 || !validHeaderName(line[:colon]) {
			current = -1
			continue
		}
		current = len(parsed)
		parsed = append(parsed, header{
			name:  strings.ToLower(string(line[:colon])),
			value: append([]byte(nil), bytes.TrimSpace(line[colon+1:])...),
		})
	}

	headers := make(map[string][]string)
	for _, header := range parsed {
		headers[header.name] = append(headers[header.name], string(header.value))
	}
	return headers
}

func validHeaderName(name []byte) bool {
	for _, b := range name {
		if b < 33 || b > 126 || b == ':' {
			return false
		}
	}
	return len(name) > 0
}

func firstHeader(headers map[string][]string, name string) string {
	values := headers[name]
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func joinHeaders(headers map[string][]string, name string) string {
	return strings.Join(headers[name], ", ")
}

var salvageWordDecoder = stdmime.WordDecoder{
	CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
		if isISO88591Charset(charset) || strings.EqualFold(charset, "us-ascii") || strings.EqualFold(charset, "ascii") {
			return charmap.Windows1252.NewDecoder().Reader(input), nil
		}
		if enc := textutil.GetEncodingByName(charset); enc != nil {
			return enc.NewDecoder().Reader(input), nil
		}
		return nil, fmt.Errorf("unsupported charset %q", charset)
	},
}

func decodeHeader(value string) string {
	decoded, err := salvageWordDecoder.DecodeHeader(normalizeISO88591EncodedWords(value))
	if err != nil {
		return value
	}
	return decoded
}

var salvageAddressParser = mail.AddressParser{WordDecoder: &salvageWordDecoder}

func parseSalvagedAddressList(value string) []Address {
	if value == "" {
		return nil
	}
	list, err := salvageAddressParser.ParseList(normalizeISO88591EncodedWords(value))
	if err != nil {
		return fallbackAddressList(value)
	}

	addresses := make([]Address, 0, len(list))
	for _, addr := range list {
		if addr.Address == "" || strings.ContainsRune(addr.Address, 0) {
			continue
		}
		email := strings.ToLower(addr.Address)
		addresses = append(addresses, Address{
			Name:   addr.Name,
			Email:  email,
			Domain: ExtractDomain(email),
		})
	}
	return addresses
}

func parseMediaTypeLenient(value string) (
	mediaType string,
	params map[string]string,
	invalidParams []string,
	err error,
) {
	mediaType, params, invalidParams, err = parseAttachmentParams(value)
	if err == nil {
		// Text is a leaf even with a stray boundary parameter. enmime decodes
		// it as such but otherwise reports content loss on its parent. Ignore
		// only this unused parsed parameter; RAW and decoding errors are intact.
		if mediaType == "text/html" || mediaType == "text/plain" {
			delete(params, "boundary")
		}
		return mediaType, params, invalidParams, nil
	}

	params = salvageMediaTypeParams(value)
	if looksLikeMultipart(value) {
		return "", nil, nil, fmt.Errorf("parse media type: %w", err)
	}
	delete(params, "boundary")

	return malformedContentType, params, nil, nil
}

func salvageMediaTypeParams(value string) map[string]string {
	separator := strings.IndexByte(value, ';')
	if separator < 0 {
		return nil
	}

	_, params, _, err := parseAttachmentParams(fallbackContentType + value[separator:])
	if err != nil {
		return nil
	}
	return params
}

func looksLikeMultipart(value string) bool {
	baseType, _, _ := strings.Cut(value, ";")
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(baseType)), "multipart")
}

// normalizeMalformedContentTypes applies the RFC 2045 default after enmime has
// parsed the headers that can identify a binary part. Keep the sentinel for
// those parts so EnvelopeFromPart does not select them as a text body.
func normalizeMalformedContentTypes(root *enmime.Part) {
	parts := root.BreadthMatchAll(func(*enmime.Part) bool { return true })
	for _, part := range parts {
		if part.Disposition == malformedContentType {
			part.Disposition = ""
		}
		if part.ContentType != malformedContentType {
			continue
		}

		recoveredType := fallbackContentType
		if part.Disposition == "" && part.FileName == "" && part.ContentID == "" {
			recoveredType = defaultContentType
			part.ContentType = defaultContentType
		}

		part.Errors = append(part.Errors, &enmime.Error{
			Name:   enmime.ErrorMalformedHeader,
			Detail: "invalid Content-Type treated as " + recoveredType,
		})
	}
}

func collectAttachments(env *enmime.Envelope) []Attachment {
	var result []Attachment
	// enmime can list an inline octet stream in both categories.
	seen := make(map[*enmime.Part]bool)
	add := func(part *enmime.Part, inline bool) {
		if seen[part] || isBodyPart(part) {
			return
		}
		seen[part] = true
		result = append(result, makeAttachment(part, inline))
	}
	for _, part := range env.Attachments {
		add(part, false)
	}
	for _, part := range env.Inlines {
		add(part, true)
	}

	// Look beyond OtherParts for named text files, but leave the single-part
	// body to enmime. A malformed part can identify an inline by Content-ID alone.
	others := env.Root.BreadthMatchAll(func(part *enmime.Part) bool {
		if part.Parent == nil || seen[part] {
			return false
		}
		parent := part.Parent
		if (part.ContentType == "text/plain" || part.ContentType == "text/html") &&
			(parent.ContentType == "multipart/alternative" || (parent.ContentType == "multipart/related" && parent.FirstChild == part)) {
			return false
		}
		return !strings.HasPrefix(part.ContentType, "multipart/") &&
			(part.FileName != "" || part.ContentType == "message/rfc822" ||
				(part.ContentType == malformedContentType && part.ContentID != ""))
	})
	for _, part := range others {
		file := makeAttachment(part, part.ContentID != "")
		if file.ContentType == "message/rfc822" && file.Filename == "" {
			file.Filename = "attached-message.eml"
		}
		result = append(result, file)
	}
	return result
}

// NormalizeListID extracts the complete angle-bracketed token from a List-Id
// header. When the header is malformed or unbracketed, it preserves the
// trimmed raw value.
func NormalizeListID(value string) string {
	value = strings.TrimSpace(value)
	start := strings.LastIndex(value, "<")
	if start < 0 {
		return value
	}

	end := strings.Index(value[start+1:], ">")
	if end < 0 {
		return value
	}

	return value[start : start+2+end]
}

// parseAddressList parses an address header using enmime's AddressList method.
func parseAddressList(env *enmime.Envelope, header string) []Address {
	list, err := env.AddressList(header)
	if err != nil || list == nil {
		return fallbackAddressList(env.GetHeader(header))
	}

	addresses := make([]Address, 0, len(list))
	for _, addr := range list {
		if addr.Address == "" || strings.ContainsRune(addr.Address, 0) {
			continue
		}
		addresses = append(addresses, Address{
			Name:   addr.Name,
			Email:  strings.ToLower(addr.Address),
			Domain: ExtractDomain(addr.Address),
		})
	}
	return addresses
}

// fallbackAddressList keeps address tokens when one malformed token causes
// enmime to reject an otherwise useful address list. A malformed recipient
// must not hide the valid recipients that share its header.
func fallbackAddressList(value string) []Address {
	var addresses []Address
	for _, token := range splitAddressTokens(value) {
		token = stripAddressDecorations(token)
		if strings.ContainsRune(token, 0) {
			continue
		}
		for _, email := range emailAddressTokenRe.FindAllString(token, -1) {
			email = strings.ToLower(email)
			addresses = append(addresses, Address{
				Email:  email,
				Domain: ExtractDomain(email),
			})
		}
	}
	return addresses
}

// splitAddressTokens splits an address header at commas that are outside
// quoted strings, comments, and angle-bracket addresses.
func splitAddressTokens(value string) []string {
	var tokens []string
	start := 0
	quoted := false
	escaped := false
	commentDepth := 0
	angleDepth := 0

	for i, r := range value {
		if escaped {
			escaped = false
			continue
		}
		if quoted {
			switch r {
			case '\\':
				escaped = true
			case '"':
				quoted = false
			}
			continue
		}
		if commentDepth > 0 {
			switch r {
			case '\\':
				escaped = true
			case '(':
				commentDepth++
			case ')':
				commentDepth--
			}
			continue
		}

		switch r {
		case '"':
			quoted = true
		case '(':
			commentDepth = 1
		case '<':
			angleDepth++
		case '>':
			if angleDepth > 0 {
				angleDepth--
			}
		case ',':
			if angleDepth == 0 {
				tokens = append(tokens, value[start:i])
				start = i + 1
			}
		}
	}

	return append(tokens, value[start:])
}

// stripAddressDecorations removes quoted display names and comments before
// salvage scans a single address token. Email-like text in either region is
// descriptive text, not a recipient address.
func stripAddressDecorations(value string) string {
	text, _ := StripAddressDecorations(value)
	return strings.ReplaceAll(text, `"`, " ")
}

// StripAddressDecorations removes comments, leaves one quote mark for each
// quoted name, and reports whether they were all closed.
func StripAddressDecorations(value string) (string, bool) {
	var stripped strings.Builder
	stripped.Grow(len(value))
	quoted := false
	escaped := false
	commentDepth := 0

	for _, r := range value {
		if escaped {
			escaped = false
			continue
		}
		if quoted {
			switch r {
			case '\\':
				escaped = true
			case '"':
				quoted = false
			}
			continue
		}
		if commentDepth > 0 {
			switch r {
			case '\\':
				escaped = true
			case '(':
				commentDepth++
			case ')':
				commentDepth--
			}
			continue
		}

		switch r {
		case '"':
			quoted = true
			stripped.WriteByte('"')
		case '(':
			commentDepth = 1
			stripped.WriteByte(' ')
		default:
			stripped.WriteRune(r)
		}
	}

	return stripped.String(), !quoted && commentDepth == 0
}

// ExtractDomain extracts the domain from an email address.
func ExtractDomain(email string) string {
	if _, domain, ok := strings.CutLast(email, "@"); ok {
		return strings.ToLower(domain)
	}
	return ""
}

// isBodyPart returns true if the part should be treated as body content
// rather than an attachment. This matches Python's behavior: text/plain and
// text/html parts without a filename and without explicit Content-Disposition:
// attachment are body parts, not attachments.
func isBodyPart(part *enmime.Part) bool {
	// Extract base media type (strip parameters like charset)
	// e.g., "text/plain; charset=utf-8" → "text/plain"
	contentType := strings.ToLower(part.ContentType)
	if idx := strings.Index(contentType, ";"); idx >= 0 {
		contentType = strings.TrimSpace(contentType[:idx])
	}
	if contentType != "text/plain" && contentType != "text/html" {
		return false
	}
	// Has filename → treat as attachment
	if part.FileName != "" {
		return false
	}
	// Explicit Content-Disposition: attachment → treat as attachment
	// Handle parameters like "attachment; filename=x"
	disposition := strings.ToLower(part.Disposition)
	if idx := strings.Index(disposition, ";"); idx >= 0 {
		disposition = strings.TrimSpace(disposition[:idx])
	}
	if disposition == "attachment" {
		return false
	}
	// Text/plain or text/html without filename and not explicitly attachment → body part
	return true
}

// makeAttachment creates an Attachment from an enmime Part.
func makeAttachment(part *enmime.Part, isInline bool) Attachment {
	content := part.Content
	hash := sha256.Sum256(content)
	disposition := strings.ToLower(strings.TrimSpace(part.Disposition))
	contentType := part.ContentType
	if contentType == malformedContentType {
		contentType = fallbackContentType
	}
	partKey := ""
	if part.PartID != "" {
		partKey = "mime:" + part.PartID
	}

	return Attachment{
		Filename:           part.FileName,
		ContentType:        contentType,
		ContentID:          contentID(part),
		Disposition:        disposition,
		PartKey:            partKey,
		Size:               len(content),
		ContentHash:        hex.EncodeToString(hash[:]),
		Content:            content,
		IsInline:           isInline || disposition == "inline",
		IsApplePlaceholder: len(part.Header.Values("X-Apple-Content-Length")) > 0,
	}
}

// contentID returns the part's Content-ID as the sender wrote it, without the
// angle brackets. enmime's Part.ContentID is URL-decoded, which turns "+" into
// a space and stops the ID matching the message's cid: references.
func contentID(part *enmime.Part) string {
	return strings.Trim(strings.TrimSpace(part.Header.Get("Content-ID")), "<>")
}

// parseReferences parses the References header into individual message IDs.
// Bracketed IDs may be adjacent ("<a><b>") or separated by whitespace.
func parseReferences(refs string) []string {
	var result []string
	for ref := range strings.FieldsSeq(strings.ReplaceAll(refs, "><", "> <")) {
		ref = strings.Trim(ref, "<>")
		if ref != "" {
			result = append(result, ref)
		}
	}
	return result
}

// dateFormats lists common email date formats for parseDate.
var dateFormats = []string{
	// RFC 5322 allows an optional weekday and seconds, plus legacy years and zones.
	"Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05 MST", "Mon, 2 Jan 2006 15:04:05 UT",
	"2 Jan 2006 15:04:05 -0700", "2 Jan 2006 15:04:05 MST", "2 Jan 2006 15:04:05 UT",
	"Mon, 2 Jan 2006 15:04 -0700", "Mon, 2 Jan 2006 15:04 MST", "Mon, 2 Jan 2006 15:04 UT",
	"2 Jan 2006 15:04 -0700", "2 Jan 2006 15:04 MST", "2 Jan 2006 15:04 UT",
	"Mon, 2 Jan 06 15:04:05 -0700", "Mon, 2 Jan 06 15:04:05 MST", "Mon, 2 Jan 06 15:04:05 UT",
	"2 Jan 06 15:04:05 -0700", "2 Jan 06 15:04:05 MST", "2 Jan 06 15:04:05 UT",
	"Mon, 2 Jan 06 15:04 -0700", "Mon, 2 Jan 06 15:04 MST", "Mon, 2 Jan 06 15:04 UT",
	"2 Jan 06 15:04 -0700", "2 Jan 06 15:04 MST", "2 Jan 06 15:04 UT",
	time.RFC850,                      // "Monday, 02-Jan-06 15:04:05 MST"
	time.ANSIC,                       // "Mon Jan _2 15:04:05 2006"
	time.UnixDate,                    // "Mon Jan _2 15:04:05 MST 2006"
	time.RFC3339,                     // "2006-01-02T15:04:05Z07:00" (ISO 8601)
	"2006-01-02T15:04:05Z",           // ISO 8601 UTC
	"2006-01-02T15:04:05-07:00",      // ISO 8601 with offset
	"2006-01-02 15:04:05 -0700",      // SQL-like format
	"2006-01-02 15:04:05",            // SQL-like without TZ
	"Mon, Jan 2 2006 15:04:05 -0700", // Weekday, US month-day order, no comma after day
}

// numericOffsetRe matches numeric timezone offsets like +0000, -0700, +00:00, -07:00.
var numericOffsetRe = regexp.MustCompile(`[+-]\d{2}:?\d{2}`)

var emailAddressTokenRe = regexp.MustCompile("[A-Za-z0-9.!#$%&'*+/=?^_`{|}~-]+@[A-Za-z0-9.-]+")

// hasNumericOffset returns true if the string contains a numeric timezone offset or Z (UTC).
// Named timezones like "MST" have platform-dependent behavior in Go's time.Parse,
// so we need to handle them specially.
func hasNumericOffset(s string) bool {
	if strings.HasSuffix(s, "Z") {
		return true
	}
	return numericOffsetRe.MatchString(s)
}

// rfc5322ZoneOffsets maps the obsolete North American timezone abbreviations
// defined in RFC 5322 section 4.3 to their fixed UTC offsets in seconds.
var rfc5322ZoneOffsets = map[string]int{
	"EDT": -4 * 3600,
	"EST": -5 * 3600,
	"CDT": -5 * 3600,
	"CST": -6 * 3600,
	"MDT": -6 * 3600,
	"MST": -7 * 3600,
	"PDT": -7 * 3600,
	"PST": -8 * 3600,
}

// RFC5322ZoneOffset returns the fixed offset in seconds for a US zone in RFC 5322 §4.3.
func RFC5322ZoneOffset(name string) (int, bool) {
	offset, ok := rfc5322ZoneOffsets[name]
	return offset, ok
}

// toUTC converts a time to UTC. If the original had a numeric offset, perform
// proper timezone conversion. For the eight named zones with fixed RFC 5322
// section 4.3 offsets (EST/EDT/CST/CDT/MST/MDT/PST/PDT), apply those offsets
// regardless of host timezone. Otherwise (unrecognized named timezone or no
// zone), keep the same local time values and mark them as UTC.
func toUTC(t time.Time, numericOffset bool) time.Time {
	if numericOffset {
		return t.UTC()
	}
	name, _ := t.Zone()
	offset, _ := RFC5322ZoneOffset(name)
	wall := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
	return wall.Add(-time.Duration(offset) * time.Second)
}

// parseDate attempts to parse a date string in various formats.
// Returns the time in UTC for consistent storage.
// Named timezones defined in RFC 5322 section 4.3 (EST, EDT, CST, CDT, MST,
// MDT, PST, PDT) use their fixed offsets; other named timezones are treated
// as UTC since their offsets cannot be reliably determined across platforms.
// parseDate returns the zero time when no known format matches; callers
// detect failure via the zero value rather than an error.
func parseDate(s string) time.Time {
	// Normalize whitespace efficiently: split on whitespace runs and rejoin
	s = strings.Join(strings.Fields(s), " ")

	// Some mbox-derived sources have a stray, unindented continuation line
	// (a lone ".") directly after the Date header. enmime folds it onto the
	// header value instead of treating it as a parse error, leaving a
	// trailing " ." that no real Date header would ever contain.
	s = strings.TrimSuffix(s, " .")

	// A zone can be followed by multiple comments, e.g. "+0000 (UTC) (sender)".
	s, _, _ = strings.Cut(s, "(")
	s = strings.TrimSpace(s)
	// Email zone names are case-insensitive, but Go's layouts expect uppercase.
	if i := strings.LastIndexByte(s, ' '); i >= 0 {
		if zone := strings.ToUpper(s[i+1:]); zone != s[i+1:] {
			s = s[:i+1] + zone
		}
	}

	// Use ParseInLocation with time.UTC so that named timezone abbreviations
	// are never resolved against the local system timezone (which is
	// platform-dependent). Numeric offsets like -0700 are absolute, and
	// RFC 5322 section 4.3 named zones are converted explicitly in toUTC.
	for _, format := range dateFormats {
		if t, err := time.ParseInLocation(format, s, time.UTC); err == nil {
			return toUTC(t, hasNumericOffset(s))
		}
	}

	return time.Time{}
}

// tagRest matches the rest of a tag through its closing '>', skipping '>'
// inside quoted attribute values. A quote that never closes falls back to
// ending the tag at the first '>'.
const tagRest = `(?:=\s*"[^"]*"|=\s*'[^']*'|[^>])*>`

// Block tags that should create line breaks when stripped.
var blockTagRe = regexp.MustCompile(`(?i)<(/?)(p|div|br|hr|h[1-6]|li|tr|td|th|blockquote|pre|table|ul|ol|dl|dt|dd)` + tagRest)

// Patterns for content-stripping tags (each needs separate pattern due to Go regex limitations).
var scriptTagRe = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
var styleTagRe = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)
var headTagRe = regexp.MustCompile(`(?is)<head[^>]*>.*?</head>`)
var htmlTagRe = regexp.MustCompile(`<[a-zA-Z/!?]` + tagRest)

// htmlElementRe matches an opening or closing tag of a common message or
// calendar formatting element. Matching a known element name (rather than
// any "<...>") keeps ordinary prose containing angle brackets — "a < b", "<3",
// "see <name> below" — from being mistaken for markup and mangled.
var htmlElementRe = regexp.MustCompile(`(?i)</?(a|b|i|u|s|p|br|wbr|em|strong|del|mark|sub|sup|small|big|strike|ins|code|pre|span|div|img|ul|ol|li|h[1-6]|blockquote|font|table|tr|td|th|mx-reply)(\s[^<>]*)?/?>`)

// htmlEntityRe matches the named and numeric entities that show up in
// otherwise tag-free text (e.g. "at 2:15&amp;k?"). A bare "&" is left alone,
// so plain messages like "Help & About" are never rewritten.
var htmlEntityRe = regexp.MustCompile(`&(amp|lt|gt|quot|apos|nbsp|#\d+|#x[0-9a-fA-F]+);`)

// HasHTMLTag recognizes common formatting tags without treating prose as HTML.
func HasHTMLTag(s string) bool { return htmlElementRe.MatchString(s) }

// DecodeEntities decodes text already known to have no HTML tags.
func DecodeEntities(s string) string {
	if htmlEntityRe.MatchString(s) {
		return html.UnescapeString(s)
	}
	return s
}

// VisibleText renders fields that may contain either HTML or plain text.
func VisibleText(s string) string {
	if HasHTMLTag(s) {
		return StripHTML(s)
	}
	return DecodeEntities(s)
}

// visibleLinkAddressRe captures href values and angle-bracketed URLs or email addresses.
var visibleLinkAddressRe = regexp.MustCompile(`(?i)\shref\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+))|<((?:https?|mailto|tel):[^<>\s]*|[^<>\s@]+@[^<>\s@]+)>`)

// VisibleTextWithLinks renders fields that may contain HTML or plain text and
// appends any link addresses that stripping markup dropped, keeping prose
// phrases intact for search.
func VisibleTextWithLinks(s string) string {
	text := VisibleText(s)
	for _, m := range visibleLinkAddressRe.FindAllStringSubmatch(s, -1) {
		address := html.UnescapeString(strings.TrimSpace(m[1] + m[2] + m[3] + m[4]))
		if address != "" && !strings.Contains(text, address) {
			if text != "" {
				text += "\n"
			}
			text += address
		}
	}
	return text
}

// StripHTML removes HTML tags, decodes entities, and normalizes whitespace.
// Block elements are converted to line breaks for readable plain text output.
//
// Note: Preformatted content (<pre>, <code>) loses its whitespace formatting
// as all runs of spaces are collapsed. This is acceptable for email preview
// where preserving exact code formatting is less important than readability.
func StripHTML(rawHTML string) string {
	return strings.TrimSpace(StripHTMLFragment(rawHTML, false))
}

// StripHTMLFragment is StripHTML without the final trim. For preformatted
// fragments it also preserves spaces and blank lines.
func StripHTMLFragment(rawHTML string, preformatted bool) string {
	// Remove script, style, and head tags entirely (including their content)
	text := scriptTagRe.ReplaceAllString(rawHTML, "")
	text = styleTagRe.ReplaceAllString(text, "")
	text = headTagRe.ReplaceAllString(text, "")

	// Add newlines for block tags to create paragraph separation.
	// Both opening and closing block tags emit newlines so consecutive
	// blocks (like </p><p>) get proper spacing. Leading/trailing blank
	// lines are removed by the final TrimSpace.
	text = blockTagRe.ReplaceAllStringFunc(text, func(match string) string {
		return "\n"
	})

	// Strip remaining HTML tags
	text = htmlTagRe.ReplaceAllString(text, "")

	// Decode HTML entities (&nbsp;, &amp;, &#160;, etc.)
	text = html.UnescapeString(text)

	// Normalize whitespace
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	if preformatted {
		return text
	}

	// Replace non-breaking spaces with regular spaces
	text = strings.ReplaceAll(text, "\u00A0", " ")

	// Collapse multiple spaces on the same line (but preserve newlines)
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	text = strings.Join(lines, "\n")

	// Collapse multiple newlines (max 2)
	for strings.Contains(text, "\n\n\n") {
		text = strings.ReplaceAll(text, "\n\n\n", "\n\n")
	}

	return text
}

// PreserveTextLines keeps typed line breaks in chat and card text mixed with markup.
func PreserveTextLines(s string) string {
	if !strings.Contains(s, "\n") {
		return s
	}
	z := xhtml.NewTokenizer(strings.NewReader(strings.ReplaceAll(s, "\r\n", "\n")))
	var out strings.Builder
	for {
		kind := z.Next()
		raw := string(z.Raw())
		if kind == xhtml.TextToken && (strings.TrimSpace(raw) != "" || strings.Trim(raw, "\r\n") == "") {
			raw = strings.ReplaceAll(raw, "\n", "<br>")
		}
		out.WriteString(raw)
		if kind == xhtml.ErrorToken {
			return out.String()
		}
	}
}

// HTMLBodyText converts message HTML to searchable text, including link addresses.
func HTMLBodyText(rawHTML string) string {
	if text, err := htmltext.Convert(rawHTML, htmltext.Options{KeepLinks: true}); err == nil && text != "" {
		return text
	}
	return StripHTML(rawHTML)
}

// GetBodyText returns the best available body text.
// Prefers plain text; falls back to stripped HTML when the plain text is blank.
func (m *Message) GetBodyText() string {
	if strings.TrimSpace(m.BodyText) == "" && m.BodyHTML != "" {
		return HTMLBodyText(m.BodyHTML)
	}
	return m.BodyText
}

// GetFirstFrom returns the first From address, or empty if none.
func (m *Message) GetFirstFrom() Address {
	if len(m.From) > 0 {
		return m.From[0]
	}
	return Address{}
}

func isCalendarPart(part *enmime.Part) bool {
	return strings.EqualFold(part.ContentType, "text/calendar") || strings.EqualFold(part.ContentType, "application/ics") || (strings.EqualFold(part.ContentType, "application/octet-stream") && strings.HasSuffix(strings.ToLower(part.FileName), ".ics"))
}

// calendarParts visits physical parts, excluding attached forwarded messages.
func calendarParts(root *enmime.Part, calendars map[*enmime.Part][]byte) []CalendarPart {
	var out []CalendarPart
	var walk func(*enmime.Part)
	walk = func(part *enmime.Part) {
		if strings.EqualFold(part.ContentType, "message/rfc822") {
			return
		}
		if isCalendarPart(part) {
			_, params, _, _ := parseMediaTypeLenient(part.Header.Get("Content-Type"))
			content, ok := calendars[part]
			if !ok {
				content = part.Content
			}
			out = append(out, CalendarPart{Content: content, Method: strings.ToUpper(params["method"])})
		}
		for child := part.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return out
}
