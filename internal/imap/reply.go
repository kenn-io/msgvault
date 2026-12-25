package imap

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	stdmime "mime"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/textproto"

	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

// parentAddressParser decodes RFC 2047 display names in legacy charsets such
// as windows-1252 or CP850, which net/mail rejects by default, so replies
// accept the same senders the archive parser reads.
var parentAddressParser = mail.AddressParser{
	WordDecoder: &stdmime.WordDecoder{CharsetReader: charset.Reader},
}

// ReplyDraft is the composed RFC822 message and its parsed representation.
type ReplyDraft struct {
	Raw    []byte
	Parsed *msgmime.Message
}

// ReplyOptions selects the recipients for a reply.
type ReplyOptions struct {
	ReplyAll      bool
	SelfAddresses []string
	Sent          bool // The archive shows the account sent the parent.
}

// ComposeOptions describes a new plain-text message.
type ComposeOptions struct {
	From    string
	To      []string
	Cc      []string
	Bcc     []string
	Subject string
	Body    string
}

type plainTextEnvelope struct {
	From, To, Cc, Bcc     []*mail.Address
	Routing               draftRouting
	Subject               string
	MessageID             string
	InReplyTo, References []string
}

// BuildReply composes a single plain-text reply from an archived message.
func BuildReply(parentRaw []byte, from, body string, now time.Time, messageID string) (ReplyDraft, error) {
	return BuildReplyWithOptions(parentRaw, from, body, ReplyOptions{}, now, messageID)
}

// BuildReplyWithOptions composes a plain-text reply with the requested
// recipient policy.
func BuildReplyWithOptions(parentRaw []byte, from, body string, options ReplyOptions, now time.Time, messageID string) (ReplyDraft, error) {
	if !utf8.ValidString(from) || strings.ContainsAny(from, "\r\n") {
		return ReplyDraft{}, errors.New("invalid reply From address")
	}
	fromAddress, err := parseOneAddress(from)
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("invalid reply From address: %w", err)
	}
	if !utf8.ValidString(body) || strings.ContainsAny(body, "\x00") {
		return ReplyDraft{}, errors.New("invalid reply body")
	}

	parent, err := mail.ReadMessage(bytes.NewReader(parentRaw))
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("read parent headers: %w", err)
	}
	if err := validateSingletonHeaders(parent.Header); err != nil {
		return ReplyDraft{}, err
	}
	to, cc, err := replyRecipients(parentRaw, parent.Header, fromAddress, options)
	if err != nil {
		return ReplyDraft{}, err
	}

	if messageID == "" {
		messageID, err = newReplyMessageID()
		if err != nil {
			return ReplyDraft{}, err
		}
	}
	messageID, err = normalizeWireMessageID(messageID)
	if err != nil {
		return ReplyDraft{}, err
	}
	parentIDs, err := parseMessageIDHeader(parent.Header.Get("Message-ID"))
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("invalid parent Message-ID: %w", err)
	}
	if len(parentIDs) > 1 {
		return ReplyDraft{}, errors.New("invalid parent Message-ID: more than one ID")
	}
	inReplyTo, err := parseMessageIDHeader(parent.Header.Get("In-Reply-To"))
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("invalid parent In-Reply-To: %w", err)
	}
	references, err := parseMessageIDHeader(parent.Header.Get("References"))
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("invalid parent References: %w", err)
	}
	if len(references) == 0 {
		references = inReplyTo
	}
	var parentID string
	if len(parentIDs) == 1 {
		parentID = parentIDs[0]
		references = append(references, parentID)
	}

	return renderPlainTextDraft(plainTextEnvelope{
		From: []*mail.Address{fromAddress}, To: to, Cc: cc,
		Subject:   normalizeReplySubject(decodeHeader(parent.Header.Get("Subject"))),
		MessageID: messageID, InReplyTo: messageIDList(parentID), References: references,
	}, body, now)
}

func messageIDList(id string) []string {
	if id == "" {
		return nil
	}
	return []string{id}
}

var surname = regexp.MustCompile(`("(?:\\.|[^"\\])*")|(^|[,;])[^,;<>"@()]+,((?:"[^"]*"|[^,;<>"@()])*<)`) // Quoted text, or "Smith,".

// parseAddresses retries a list with each "Smith, Bob <...>" read as Bob, and returns what it parsed.
func parseAddresses(value string) ([]*mail.Address, string, error) {
	addresses, err := parentAddressParser.ParseList(value)
	if err != nil {
		value = surname.ReplaceAllString(value, "$1$2$3")
		addresses, err = parentAddressParser.ParseList(value)
	}
	return addresses, value, err //nolint:wrapcheck // Callers replace it with their own message.
}

// HeaderAddresses reads repeated address headers, refusing partial recovery of a damaged list.
func HeaderAddresses(header mail.Header, name string) ([]*mail.Address, error) {
	var result []*mail.Address
	invalid := fmt.Errorf("the original message's %s line has an entry that is not a readable email address", name)
	for _, value := range headerValues(header, name) {
		if value = strings.TrimSpace(value); value == "" || name == "To" && value == "<>" {
			continue
		}
		addresses, value, err := parseAddresses(value)
		if err != nil {
			clean, balanced := msgmime.StripAddressDecorations(value)
			if !balanced {
				return nil, invalid
			}
			addresses = nil
			for _, token := range strings.FieldsFunc(clean, func(r rune) bool { return r == ',' || r == ';' }) {
				token = strings.TrimSpace(token)
				if token == "" {
					continue
				}
				address, err := parentAddressParser.Parse(token)
				if prefix, rest, ok := strings.Cut(token, "<"); err != nil && ok {
					inner, closed := strings.CutSuffix(rest, ">")
					if !closed || strings.Contains(prefix, "@") && len(strings.Fields(prefix)) > 1 {
						return nil, invalid
					}
					address, err = mail.ParseAddress(strings.TrimSpace(inner))
				}
				if err != nil {
					return nil, invalid
				}
				addresses = append(addresses, address)
			}
			if len(addresses) == 0 {
				return nil, invalid
			}
		}
		for _, address := range addresses {
			if validateAddress(address) != nil {
				return nil, invalid
			}
		}
		result = append(result, addresses...)
	}
	return result, nil
}

func replyRecipients(parentRaw []byte, header mail.Header, from *mail.Address, options ReplyOptions) (to, cc []*mail.Address, err error) {
	excluded := map[string]struct{}{store.NormalizeIdentifierForCompare(from.Address): {}}
	for _, address := range options.SelfAddresses {
		key := strings.TrimSpace(address)
		if parsed, err := mail.ParseAddress(key); err == nil {
			key = parsed.Address
		}
		excluded[store.NormalizeIdentifierForCompare(key)] = struct{}{}
	}
	self := func(address *mail.Address) bool {
		_, ok := excluded[store.NormalizeIdentifierForCompare(address.Address)]
		return ok
	}
	authors, _, authorsErr := parseAddresses(header.Get("From")) // A comment may hold a later "<".
	if _, closed := msgmime.StripAddressDecorations(header.Get("From")); authorsErr != nil && closed {
		authors = []*mail.Address{trailingAddress(header.Get("From"))} // An unquoted name such as Me @ Home.
	}
	own := options.Sent && len(authors) > 0 && !slices.ContainsFunc(authors, func(a *mail.Address) bool { return a == nil || !self(a) })
	if own { // Reply-To is for others' answers.
		recipients, err := HeaderAddresses(header, "To")
		own = err != nil || slices.ContainsFunc(recipients, func(a *mail.Address) bool { return !self(a) })
	}
	replyTo, absent := header.Get("Reply-To"), header["Reply-To"] == nil
	if own {
		replyTo = from.String()
	} else if replyTo == "" {
		replyTo = header.Get("From")
	}
	primary, _, parseErr := parseAddresses(replyTo)
	if !absent && header.Get("Reply-To") == "" { // A blank Reply-To gets no retry on From.
		primary, parseErr = parentAddressParser.ParseList(replyTo)
	}
	if parseErr != nil && absent {
		// Only recover From, and only to an address the archive reads there.
		sender := trailingAddress(replyTo)
		archived, archiveErr := msgmime.Parse(parentRaw)
		if sender == nil || archiveErr != nil || !slices.ContainsFunc(archived.From, func(a msgmime.Address) bool { return strings.EqualFold(a.Email, sender.Address) }) {
			return nil, nil, errors.New("parent has invalid From or Reply-To")
		}
		primary, parseErr = []*mail.Address{sender}, nil
	}
	if parseErr != nil || len(primary) == 0 {
		return nil, nil, errors.New("parent has invalid From or Reply-To")
	}
	for _, address := range primary {
		if err := validateAddress(address); err != nil {
			return nil, nil, fmt.Errorf("parent has invalid reply address: %w", err)
		}
	}
	if !options.ReplyAll && !own {
		if slices.ContainsFunc(primary, func(a *mail.Address) bool { return !self(a) }) {
			return primary, nil, nil
		}
		if !absent {
			sender := trailingAddress(header.Get("From"))
			if sender == nil || !self(sender) {
				return primary, nil, nil
			}
		}
	}
	parentTo, err := HeaderAddresses(header, "To")
	if err != nil {
		return nil, nil, err
	}
	var parentCc []*mail.Address
	if options.ReplyAll {
		parentCc, err = HeaderAddresses(header, "Cc")
		if err != nil {
			return nil, nil, err
		}
	}
	seen := make(map[string]struct{}, len(primary)+len(parentTo)+len(parentCc))
	appendVisible := func(dst []*mail.Address, addresses []*mail.Address) []*mail.Address {
		for _, address := range addresses {
			key := store.NormalizeIdentifierForCompare(address.Address)
			if _, ok := excluded[key]; ok {
				continue
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			dst = append(dst, address)
		}
		return dst
	}
	to = appendVisible(to, primary)
	to = appendVisible(to, parentTo)
	cc = appendVisible(cc, parentCc)
	if len(to) == 0 && len(cc) == 0 {
		clear(excluded)
		return appendVisible(nil, primary), nil, nil
	}
	return to, cc, nil
}

// trailingAddress reads from the last "<", ignoring a display name that
// may be malformed, such as an unquoted "Smith, Ann". It returns nil when no
// address can be read there.
func trailingAddress(value string) *mail.Address {
	address, _ := parentAddressParser.Parse(value[max(strings.LastIndexByte(value, '<'), 0):])
	return address
}

func newReplyMessageID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate reply Message-ID: %w", err)
	}
	return hex.EncodeToString(raw[:]) + "@msgvault.local", nil
}

func parseOneAddress(value string) (*mail.Address, error) {
	addresses, err := mail.ParseAddressList(value)
	if err != nil || len(addresses) != 1 {
		return nil, errors.New("expected exactly one address")
	}
	if err := validateAddress(addresses[0]); err != nil {
		return nil, err
	}
	return addresses[0], nil
}

func validateAddress(address *mail.Address) error {
	if address == nil || address.Address == "" || strings.ContainsAny(address.Address, "\r\n") || !utf8.ValidString(address.Address) {
		return errors.New("address is empty or malformed")
	}
	if _, err := mail.ParseAddress(address.String()); err != nil {
		return fmt.Errorf("parse address: %w", err)
	}
	return nil
}

func validHeaderValue(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func decodeHeader(value string) string {
	decoded, err := parentAddressParser.WordDecoder.DecodeHeader(value)
	if err != nil {
		return value
	}
	return decoded
}

func validateSingletonHeaders(header mail.Header) error {
	for _, name := range []string{"From", "Reply-To", "Message-ID", "In-Reply-To", "References", "Subject"} {
		if len(headerValues(header, name)) > 1 {
			return fmt.Errorf("parent contains duplicate %s headers", name)
		}
	}
	return nil
}

func headerValues(header mail.Header, name string) []string {
	var values []string
	for key, entries := range header {
		if strings.EqualFold(key, name) {
			values = append(values, entries...)
		}
	}
	return values
}

// normalizeWireMessageID accepts one message ID with or without angle
// brackets and returns it bare.
func normalizeWireMessageID(value string) (string, error) {
	value = strings.TrimSpace(value)
	if len(value) < 3 || value[0] != '<' || value[len(value)-1] != '>' {
		if strings.Contains(value, "<") || strings.Contains(value, ">") {
			return "", errors.New("malformed angle brackets")
		}
		value = "<" + value + ">"
	}
	return validBareMessageID(value[1 : len(value)-1])
}

func validBareMessageID(inner string) (string, error) {
	if inner == "" || strings.ContainsAny(inner, "\r\n<> \t()") || !utf8.ValidString(inner) {
		return "", errors.New("malformed Message-ID")
	}
	return inner, nil
}

// parseMessageIDHeader returns every message ID in a Message-ID, In-Reply-To,
// or References header value, bare and in order. RFC 5322 comments in
// parentheses are skipped, including nested and escaped ones. A bare token
// without angle brackets is accepted as one ID, as older mail software emits
// them. Any other text is an error.
func parseMessageIDHeader(value string) ([]string, error) {
	var ids []string
	depth := 0
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case depth > 0:
			switch c {
			case '\\':
				i++
			case '(':
				depth++
			case ')':
				depth--
			}
		case c == '(':
			depth++
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
		case c == '<':
			end := strings.IndexByte(value[i:], '>')
			if end < 0 {
				return nil, errors.New("unterminated angle bracket")
			}
			id, err := validBareMessageID(value[i+1 : i+end])
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
			i += end
		case c == ')' || c == '>':
			return nil, errors.New("malformed angle brackets")
		default:
			end := strings.IndexAny(value[i:], " \t\r\n(<")
			if end < 0 {
				end = len(value) - i
			}
			id, err := validBareMessageID(value[i : i+end])
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
			i += end - 1
		}
	}
	if depth != 0 {
		return nil, errors.New("unterminated comment")
	}
	return ids, nil
}

func normalizeReplySubject(subject string) string {
	subject = strings.TrimSpace(subject)
	for len(subject) >= 3 && strings.EqualFold(subject[:3], "re:") {
		subject = strings.TrimSpace(subject[3:])
	}
	if subject == "" {
		return "Re:"
	}
	return "Re: " + subject
}

func isASCII(value string) bool {
	for i := range len(value) {
		if value[i] >= 0x80 {
			return false
		}
	}
	return true
}

func formatAddresses(addresses []*mail.Address) string {
	values := make([]string, len(addresses))
	for i, address := range addresses {
		values[i] = address.String()
	}
	return strings.Join(values, ", ")
}

func formatMessageIDs(ids []string) string {
	values := make([]string, len(ids))
	for i, id := range ids {
		values[i] = "<" + id + ">"
	}
	return strings.Join(values, " ")
}

func writeFoldedHeader(raw *bytes.Buffer, name, value string) {
	const width = 78
	line := name + ": "
	for token := range strings.FieldsSeq(value) {
		if len(line)+len(token)+1 > width && line != name+": " {
			raw.WriteString(line + "\r\n")
			line = " "
		}
		if line != " " && !strings.HasSuffix(line, " ") {
			line += " "
		}
		line += token
	}
	raw.WriteString(line + "\r\n")
}

// BuildDraftReplacement replaces a draft body while preserving its envelope
// and thread headers and assigning a new Date and Message-ID.
func BuildDraftReplacement(currentRaw []byte, body string, now time.Time, messageID string) (ReplyDraft, error) {
	if len(currentRaw) == 0 {
		return ReplyDraft{}, errors.New("draft message is empty")
	}
	if !utf8.ValidString(body) || strings.ContainsAny(body, "\x00") {
		return ReplyDraft{}, errors.New("invalid draft body")
	}
	message, err := mail.ReadMessage(bytes.NewReader(currentRaw))
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("read draft headers: %w", err)
	}
	if err := validateSingletonHeaders(message.Header); err != nil {
		return ReplyDraft{}, err
	}
	for _, name := range []string{"Content-Type", "Content-Disposition", "Content-Transfer-Encoding"} {
		if len(headerValues(message.Header, name)) > 1 {
			return ReplyDraft{}, fmt.Errorf("duplicate draft %s header", name)
		}
	}
	if disposition := message.Header.Get("Content-Disposition"); disposition != "" {
		kind, params, err := stdmime.ParseMediaType(disposition)
		if err != nil || strings.EqualFold(kind, "attachment") || params["filename"] != "" {
			return ReplyDraft{}, errors.New("draft body is a file")
		}
	}
	contentType := message.Header.Get("Content-Type")
	var richType string
	var richParams map[string]string
	if contentType != "" {
		mediaType, params, err := stdmime.ParseMediaType(contentType)
		if err != nil {
			return ReplyDraft{}, fmt.Errorf("invalid draft Content-Type: %w", err)
		}
		if params["name"] != "" {
			return ReplyDraft{}, errors.New("draft body is a file")
		}
		if mediaType == "multipart/alternative" || mediaType == "multipart/mixed" || mediaType == "multipart/related" {
			switch strings.ToLower(message.Header.Get("Content-Transfer-Encoding")) {
			case "", "7bit", "8bit", "binary":
			default:
				return ReplyDraft{}, errors.New("unsupported multipart transfer encoding")
			}
			richType, richParams = mediaType, params
		} else if !strings.EqualFold(mediaType, "text/plain") {
			return ReplyDraft{}, errors.New("draft replacement requires a plain-text message or text and HTML alternatives")
		}
	}
	parsedCurrent, err := msgmime.Parse(currentRaw)
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("parse draft MIME: %w", err)
	}
	if parsedCurrent.Incomplete {
		return ReplyDraft{}, errors.New("draft MIME has severe parse errors")
	}
	if richType == "" && (len(parsedCurrent.Attachments) != 0 || parsedCurrent.BodyHTML != "") {
		return ReplyDraft{}, errors.New("draft replacement does not support multipart or attachments")
	}

	from, err := parseDraftHeaderAddresses(message.Header, "From", true)
	if err != nil {
		return ReplyDraft{}, err
	}
	to, err := parseDraftHeaderAddresses(message.Header, "To", false)
	if err != nil {
		return ReplyDraft{}, err
	}
	cc, err := parseDraftHeaderAddresses(message.Header, "Cc", false)
	if err != nil {
		return ReplyDraft{}, err
	}
	bcc, err := parseDraftHeaderAddresses(message.Header, "Bcc", false)
	if err != nil {
		return ReplyDraft{}, err
	}
	routing, err := parseDraftRouting(message.Header, currentRaw)
	if err != nil {
		return ReplyDraft{}, err
	}
	if len(from) != 1 || len(to)+len(cc)+len(bcc) == 0 {
		return ReplyDraft{}, errors.New("draft must contain one From and at least one recipient")
	}
	subject := decodeHeader(message.Header.Get("Subject"))
	if !validHeaderValue(subject) {
		return ReplyDraft{}, errors.New("invalid draft Subject header")
	}
	inReplyTo, err := parseMessageIDHeader(message.Header.Get("In-Reply-To"))
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("invalid draft In-Reply-To: %w", err)
	}
	references, err := parseMessageIDHeader(message.Header.Get("References"))
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("invalid draft References: %w", err)
	}
	if messageID == "" {
		messageID, err = newReplyMessageID()
		if err != nil {
			return ReplyDraft{}, err
		}
	}
	messageID, err = normalizeWireMessageID(messageID)
	if err != nil {
		return ReplyDraft{}, err
	}

	envelope := plainTextEnvelope{
		From: from, To: to, Cc: cc, Bcc: bcc, Routing: routing,
		Subject: subject, MessageID: messageID,
		InReplyTo: inReplyTo, References: references,
	}
	if richType != "" {
		return renderRichDraft(envelope, body, now, currentRaw, message.Body, richType, richParams)
	}
	return renderPlainTextDraft(envelope, body, now)
}

func parseDraftHeaderAddresses(header mail.Header, name string, required bool) ([]*mail.Address, error) {
	values := headerValues(header, name)
	if len(values) == 0 {
		if required {
			return nil, fmt.Errorf("draft is missing %s header", name)
		}
		return nil, nil
	}
	addresses, err := parentAddressParser.ParseList(strings.Join(values, ", "))
	if err != nil {
		return nil, fmt.Errorf("invalid draft %s header: %w", name, err)
	}
	for _, address := range addresses {
		if err := validateAddress(address); err != nil {
			return nil, fmt.Errorf("invalid draft %s address: %w", name, err)
		}
	}
	return addresses, nil
}

type draftRouting struct {
	raw []byte
}

func parseDraftRouting(header mail.Header, currentRaw []byte) (draftRouting, error) {
	var routing draftRouting
	if values := headerValues(header, "Sender"); len(values) > 0 {
		if len(values) != 1 {
			return draftRouting{}, errors.New("draft must contain at most one Sender header")
		}
		sender, err := parentAddressParser.Parse(values[0])
		if err != nil || validateAddress(sender) != nil {
			return draftRouting{}, errors.New("invalid draft Sender header")
		}
	}
	replyTo, err := parseDraftHeaderAddresses(header, "Reply-To", false)
	if err != nil {
		return draftRouting{}, err
	}
	if values := headerValues(header, "Reply-To"); len(values) > 1 || (len(values) == 1 && len(replyTo) == 0) {
		return draftRouting{}, errors.New("invalid draft Reply-To header")
	}
	// Refolding can collapse significant spaces inside quoted local parts.
	fields, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(currentRaw)))
	if err != nil {
		return draftRouting{}, fmt.Errorf("read draft headers: %w", err)
	}
	for _, name := range []string{"Sender", "Reply-To"} {
		// The parsers can disagree about whitespace before the colon.
		if fields.FieldsByKey(name).Len() != len(headerValues(header, name)) {
			return draftRouting{}, fmt.Errorf("ambiguous draft %s header", name)
		}
		field, err := fields.Raw(name)
		if err != nil {
			return draftRouting{}, fmt.Errorf("read draft %s header: %w", name, err)
		}
		// The address parser discards comments without checking their bytes.
		if !validHeaderValue(strings.NewReplacer("\r\n", " ", "\t", " ").Replace(string(field))) {
			return draftRouting{}, fmt.Errorf("invalid draft %s header", name)
		}
		routing.raw = append(routing.raw, field...)
	}
	return routing, nil
}

func (r draftRouting) writeHeaders(raw *bytes.Buffer) {
	raw.Write(r.raw)
}

// SetSenderName adds a valid inferred name to the From header and ignores unusable names.
func (d *ReplyDraft) SetSenderName(name string) error {
	if name == "" || !validHeaderValue(name) {
		return nil
	}
	before, rest, ok := bytes.Cut(d.Raw, []byte("\r\nFrom: "))
	line, after, end := bytes.Cut(rest, []byte("\r\n"))
	from, err := mail.ParseAddress(string(line)) // Parsed.From lowercases the address.
	if !ok || !end || err != nil {
		return errors.New("missing draft From header")
	}
	from.Name, d.Parsed.From[0].Name = name, name
	d.Raw = fmt.Appendf(slices.Clip(before), "\r\nFrom: %s\r\n%s", from.String(), after)
	return nil
}
