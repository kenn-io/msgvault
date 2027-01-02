package pst

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// BuildRFC5322 constructs raw RFC 5322/MIME bytes from a MessageEntry and its
// attachments.
//
// Strategy:
//  1. If TransportHeaders is non-empty, use those verbatim as the message
//     headers, filling a missing Subject and missing threading headers from
//     MAPI and stripping existing MIME content headers we will replace.
//  2. Otherwise, synthesize headers from MAPI properties.
//  3. Build the body as multipart/alternative when both text and HTML are
//     present, or as a simple text/plain or text/html part when only one
//     exists.
//  4. When attachments are present, wrap the body in multipart/mixed.
func BuildRFC5322(msg *MessageEntry, attachments []AttachmentEntry) ([]byte, error) {
	// headerBuf holds all RFC 5322 header lines (without the trailing blank line).
	// bodyBuf holds the MIME body (MIME-Version, Content-Type, blank line, body).
	var headerBuf, bodyBuf bytes.Buffer

	// Write message-identifying headers.
	if msg.TransportHeaders != "" {
		present := writeTransportHeaders(&headerBuf, msg.TransportHeaders)
		if !present["subject"] {
			writeSubjectHeader(&headerBuf, msg.Subject)
		}
		writeThreadingHeaders(&headerBuf, msg, present)
	} else {
		writeSynthesizedHeaders(&headerBuf, msg)
	}

	hasText := msg.BodyText != ""
	hasHTML := msg.BodyHTML != ""
	hasAtts := len(attachments) > 0

	switch {
	case hasAtts:
		// Render the body sub-part first so we can derive a deterministic,
		// collision-safe boundary for the outer multipart/mixed container.
		bh := make(textproto.MIMEHeader)
		var bodyPart bytes.Buffer
		if hasText && hasHTML {
			altBoundary, altBytes := buildMultipartAlternative(msg.BodyText, msg.BodyHTML)
			bh.Set("Content-Type", fmt.Sprintf(`multipart/alternative; boundary="%s"`, altBoundary))
			bodyPart.Write(altBytes)
		} else if hasHTML {
			bh.Set("Content-Type", "text/html; charset=utf-8")
			bh.Set("Content-Transfer-Encoding", "quoted-printable")
			writeQP(&bodyPart, msg.BodyHTML)
		} else {
			bh.Set("Content-Type", "text/plain; charset=utf-8")
			bh.Set("Content-Transfer-Encoding", "quoted-printable")
			writeQP(&bodyPart, msg.BodyText)
		}

		// Wrap body and attachments in multipart/mixed with a repeatable boundary
		// that cannot collide with the body or any nested attachment content.
		mixedPayload := make([][]byte, 0, 1+len(attachments))
		mixedPayload = append(mixedPayload, bodyPart.Bytes())
		for i := range attachments {
			mixedPayload = append(mixedPayload, attachments[i].Content)
		}
		mw := multipart.NewWriter(&bodyBuf)
		_ = mw.SetBoundary(deterministicBoundary("mixed", mixedPayload...))
		fmt.Fprintf(&headerBuf, "MIME-Version: 1.0\r\nContent-Type: multipart/mixed;\r\n\tboundary=%q\r\n\r\n", mw.Boundary())

		pw, _ := mw.CreatePart(bh)
		_, _ = pw.Write(bodyPart.Bytes())

		// Attachment parts.
		for i := range attachments {
			att := &attachments[i]
			ah := make(textproto.MIMEHeader)
			fname := sanitizeFilename(att.Filename)
			if fname == "" && att.ContentID != "" && strings.HasPrefix(attachmentContentType(att.MIMEType, ""), "text/") {
				fname = "attachment" // parsers take unnamed inline text for the body
			}
			ah.Set("Content-Type", attachmentContentType(att.MIMEType, fname))
			disposition := "attachment"
			if att.ContentID != "" {
				cid := sanitizeContentID(att.ContentID)
				ah.Set("Content-Id", "<"+cid+">")
				disposition = "inline"
			}
			ah.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": fname}))
			mediaType, _, _ := mime.ParseMediaType(att.MIMEType)
			if strings.EqualFold(mediaType, "message/rfc822") &&
				!bytes.Contains(att.Content, []byte(mw.Boundary())) &&
				bytes.IndexByte(att.Content, 0) < 0 {
				ah.Set("Content-Transfer-Encoding", "8bit")
				pw, _ := mw.CreatePart(ah)
				_, _ = pw.Write(att.Content)
			} else {
				ah.Set("Content-Transfer-Encoding", "base64")
				pw, _ := mw.CreatePart(ah)
				enc := base64.NewEncoder(base64.StdEncoding, pw)
				_, _ = enc.Write(att.Content)
				_ = enc.Close()
			}
		}
		_ = mw.Close()

	case hasText && hasHTML:
		// multipart/alternative with no attachments.
		altBoundary, altBytes := buildMultipartAlternative(msg.BodyText, msg.BodyHTML)
		fmt.Fprintf(&headerBuf, "MIME-Version: 1.0\r\nContent-Type: multipart/alternative;\r\n\tboundary=%q\r\n\r\n", altBoundary)
		bodyBuf.Write(altBytes)

	case hasHTML:
		headerBuf.WriteString("MIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
		writeQP(&bodyBuf, msg.BodyHTML)

	default:
		// text/plain only, or empty body.
		headerBuf.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
		writeQP(&bodyBuf, msg.BodyText)
	}

	return append(headerBuf.Bytes(), bodyBuf.Bytes()...), nil
}

// attachmentContentType adds filename to the media type stored in the PST,
// keeping its other parameters, such as a calendar invitation's method.
func attachmentContentType(stored, filename string) string {
	mediaType, params, err := mime.ParseMediaType(stored)
	if err != nil && !errors.Is(err, mime.ErrInvalidMediaParameter) {
		mediaType = "application/octet-stream"
	}
	// The content is written as one base64 part, which MIME forbids for a
	// multipart type (RFC 2045 section 6.4). Its parameters describe that type.
	if strings.HasPrefix(mediaType, "multipart/") {
		mediaType, params = "application/octet-stream", nil
	}
	if params == nil {
		params = make(map[string]string)
	}
	// On any other type, a boundary would still make parsers look for nested
	// parts in the content and lose the attachment.
	delete(params, "boundary")
	if filename != "" {
		params["name"] = filename
	}
	return mime.FormatMediaType(mediaType, params)
}

// buildMultipartAlternative renders a deterministic multipart/alternative body
// whose boundary does not appear in either encoded part.
func buildMultipartAlternative(text, html string) (string, []byte) {
	var textBuf, htmlBuf bytes.Buffer
	writeQP(&textBuf, text)
	writeQP(&htmlBuf, html)

	boundary := deterministicBoundary("alt", textBuf.Bytes(), htmlBuf.Bytes())
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.SetBoundary(boundary)

	th := make(textproto.MIMEHeader)
	th.Set("Content-Type", "text/plain; charset=utf-8")
	th.Set("Content-Transfer-Encoding", "quoted-printable")
	pw, _ := mw.CreatePart(th)
	_, _ = pw.Write(textBuf.Bytes())

	hh := make(textproto.MIMEHeader)
	hh.Set("Content-Type", "text/html; charset=utf-8")
	hh.Set("Content-Transfer-Encoding", "quoted-printable")
	pw, _ = mw.CreatePart(hh)
	_, _ = pw.Write(htmlBuf.Bytes())

	_ = mw.Close()
	return boundary, buf.Bytes()
}

// deterministicBoundary returns a repeatable RFC 2046 boundary derived from
// kind and payloads that does not occur in any payload byte slice.
func deterministicBoundary(kind string, payloads ...[]byte) string {
	h := sha256.New()
	_, _ = h.Write([]byte(kind))
	var lenBuf [8]byte
	for _, p := range payloads {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(p)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write(p)
	}
	base := h.Sum(nil)

	for attempt := uint64(0); ; attempt++ {
		var candidate string
		if attempt == 0 {
			candidate = "msgvault-" + hex.EncodeToString(base[:16])
		} else {
			ah := sha256.New()
			_, _ = ah.Write(base)
			binary.LittleEndian.PutUint64(lenBuf[:], attempt)
			_, _ = ah.Write(lenBuf[:])
			candidate = "msgvault-" + hex.EncodeToString(ah.Sum(nil)[:16])
		}
		needle := []byte(candidate)
		collides := false
		for _, p := range payloads {
			if bytes.Contains(p, needle) {
				collides = true
				break
			}
		}
		if !collides {
			return candidate
		}
	}
}

// writeTransportHeaders writes the original transport headers to buf,
// stripping any existing MIME content headers that we will replace. It reports
// which of the headers that MAPI can fill were supplied.
func writeTransportHeaders(buf *bytes.Buffer, headers string) map[string]bool {
	headers = strings.ReplaceAll(headers, "\r\n", "\n")
	headers = strings.ReplaceAll(headers, "\r", "\n")
	present := make(map[string]bool)
	var field []string
	flush := func() {
		if len(field) == 0 {
			return
		}
		name, value, _ := strings.Cut(field[0], ":")
		name = strings.ToLower(strings.TrimSpace(name))
		switch name {
		case "mime-version", "content-type", "content-transfer-encoding":
			return
		case "message-id", "in-reply-to", "references":
			if strings.TrimSpace(value+strings.Join(field[1:], "")) == "" {
				return
			}
			present[name] = true
		case "subject":
			// An empty Subject is what the sender sent, so it counts as supplied.
			present[name] = true
		}
		for _, line := range field {
			buf.WriteString(line)
			buf.WriteString("\r\n")
		}
	}
	for line := range strings.SplitSeq(headers, "\n") {
		if len(field) == 0 && line != "" && !strings.Contains(line, ":") {
			continue
		}
		if line == "" {
			break
		}
		if line[0] == ' ' || line[0] == '\t' {
			field = append(field, line)
			continue
		}
		flush()
		field = []string{line}
	}
	flush()
	return present
}

// writeSynthesizedHeaders writes RFC 5322 headers synthesized from MAPI
// properties when TransportMessageHeaders is absent.
func writeSynthesizedHeaders(buf *bytes.Buffer, msg *MessageEntry) {
	if email := unquoteBareAddress(msg.SenderEmail); strings.Contains(email, "@") {
		writeHeader(buf, "From", formatAddr(msg.SenderName, email))
	} else {
		name := strings.TrimSpace(msg.SenderName)
		if name == "" {
			name = email
		}
		writeHeader(buf, "From", formatNamedParticipant(name))
	}

	if list := formatDisplayList(msg.DisplayTo, msg.to); list != "" {
		writeHeader(buf, "To", list)
	}
	if list := formatDisplayList(msg.DisplayCc, msg.cc); list != "" {
		writeHeader(buf, "Cc", list)
	}
	if list := formatDisplayList(msg.DisplayBcc, msg.bcc); list != "" {
		writeHeader(buf, "Bcc", list)
	}

	t := msg.SentAt
	if t.IsZero() {
		t = msg.ReceivedAt
	}
	if t.IsZero() {
		t = msg.CreationTime
	}
	if !t.IsZero() {
		writeHeader(buf, "Date", t.Format(time.RFC1123Z))
	}

	writeSubjectHeader(buf, msg.Subject)
	writeThreadingHeaders(buf, msg, nil)
	writeHeader(buf, "X-Msgvault-Source", "pst")
	writeHeader(buf, "X-Msgvault-Synthesized", "true")
}

var lineBreaks = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

// maxHeaderLine is the RFC 5322 line limit, not counting the CRLF.
const maxHeaderLine = 998

// writeSubjectHeader writes the PST subject with a space for each line break,
// so the words around it stay separate. A subject too long for one line is
// folded between encoded words, where parsers ignore the added whitespace.
func writeSubjectHeader(buf *bytes.Buffer, subject string) {
	if subject == "" {
		return
	}
	subject = lineBreaks.Replace(subject)
	value := mime.QEncoding.Encode("utf-8", subject)
	if len("Subject: ")+len(value) > maxHeaderLine {
		// Encode returns plain ASCII unchanged. Folding that at its own spaces
		// would lose repeated spaces and tabs, and it may have no spaces at all.
		if value == subject {
			var words []string
			for chunk := range slices.Chunk([]byte(subject), 45) {
				words = append(words, "=?utf-8?b?"+base64.StdEncoding.EncodeToString(chunk)+"?=")
			}
			value = strings.Join(words, " ")
		}
		value = strings.ReplaceAll(value, " ", "\r\n ")
	}
	writeHeader(buf, "Subject", value)
}

// writeThreadingHeaders fills only fields not supplied by transport headers.
func writeThreadingHeaders(buf *bytes.Buffer, msg *MessageEntry, present map[string]bool) {
	for _, field := range []struct{ name, value string }{
		{"Message-Id", msg.MessageID}, {"In-Reply-To", msg.InReplyTo}, {"References", msg.References},
	} {
		value := strings.TrimSpace(sanitizeHeaderValue(field.value))
		if present[strings.ToLower(field.name)] || value == "" {
			continue
		}
		if field.name != "References" && !strings.HasPrefix(value, "<") {
			value = "<" + value + ">"
		}
		writeHeader(buf, field.name, value)
	}
}

func writeHeader(buf *bytes.Buffer, name, value string) {
	buf.WriteString(name)
	buf.WriteString(": ")
	buf.WriteString(value)
	buf.WriteString("\r\n")
}

// sanitizeHeaderValue strips CR and LF characters to prevent header injection.
func sanitizeHeaderValue(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, s)
}

// sanitizeFilename strips path components and dangerous characters from
// attachment filenames sourced from PST data. Handles both Unix and Windows
// path separators since PST data originates on Windows.
func sanitizeFilename(name string) string {
	// Normalize Windows backslash separators before calling filepath.Base.
	name = strings.ReplaceAll(name, `\`, "/")
	name = filepath.Base(name)
	if name == "." {
		return ""
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
}

// sanitizeContentID strips characters that could break the Content-Id
// angle-bracket wrapper.
func sanitizeContentID(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '<', '>', '\r', '\n':
			return -1
		default:
			return r
		}
	}, s)
}

// formatAddr formats a display name + email as "Name <email>" or just email.
func formatAddr(name, email string) string {
	email = sanitizeHeaderValue(email)
	if name == "" && email == "" {
		return ""
	}
	if name == "" {
		return email
	}
	if email == "" {
		return mime.QEncoding.Encode("utf-8", name)
	}
	// Take only the quoted or encoded name from mail.Address. Its String method
	// would also rewrite the address, which breaks Exchange aliases without "@"
	// and local parts that are already quoted.
	name = sanitizeHeaderValue(name)
	phrase := strings.TrimSuffix((&mail.Address{Name: name}).String(), "<@>")
	// mail.Address leaves a backslash bare in Q-encoded names, and parsers then
	// drop the name. Base64 hides it. Encode returns ASCII names unchanged, and
	// those are already quoted correctly.
	if strings.Contains(name, `\`) {
		if encoded := mime.BEncoding.Encode("utf-8", name); encoded != name {
			phrase = encoded + " "
		}
	}
	return phrase + "<" + email + ">"
}

func unquoteBareAddress(p string) string {
	if len(p) >= 2 && (p[0] == '\'' || p[0] == '"') && p[0] == p[len(p)-1] {
		inner := p[1 : len(p)-1]
		if addr, err := mail.ParseAddress(inner); err == nil && addr.Address == inner {
			return inner
		}
	}
	return p
}

func formatNamedParticipant(name string) string {
	if addr, err := mail.ParseAddress(unquoteBareAddress(name)); err == nil {
		return formatMailbox(addr.Name, addr.Address)
	}
	return formatUnparsedParticipant(sanitizeHeaderValue(name))
}

func formatUnparsedParticipant(name string) string {
	if _, err := mail.ParseAddressList(name); name == "" || err == nil {
		return name
	}
	label, address, _ := strings.Cut(name, "<")
	if addr, err := mail.ParseAddress("<" + address); err == nil {
		return formatMailbox(strings.TrimSpace(label), addr.Address)
	}
	return synthesizeMailbox(name)
}

var addressWord = regexp.MustCompile(`\S@\S`)

// synthesizeMailbox gives a name a placeholder address, leaving text that
// already holds an address as it is.
func synthesizeMailbox(name string) string {
	if addressWord.MatchString(name) {
		return name
	}
	return formatMailbox(name, name+"@pst.invalid")
}

func formatMailbox(name, address string) string {
	quoted := (&mail.Address{Address: address}).String()
	return formatAddr(name, quoted[1:len(quoted)-1])
}

// formatDisplayList formats the recipient table's rows. The display names fill
// in when there are no rows, or for the rows that hold neither name nor address.
func formatDisplayList(display string, recipients []mail.Address) string {
	names := splitDisplayNames(display)
	cleaned := make([]string, 0, len(names))
	useNames := len(recipients) == 0
	for _, r := range recipients {
		names = withoutDisplayName(names, cmp.Or(r.Name, r.Address))
		switch {
		case r.Address != "":
			if strings.EqualFold(unquoteBareAddress(r.Name), r.Address) {
				r.Name = ""
			}
			cleaned = append(cleaned, formatMailbox(r.Name, r.Address))
		case r.Name != "":
			cleaned = append(cleaned, formatNamedParticipant(r.Name))
		default:
			useNames = true
		}
	}
	if useNames {
		for _, name := range names {
			cleaned = append(cleaned, formatNamedParticipant(name))
		}
	}
	return strings.Join(cleaned, ", ")
}

func splitDisplayNames(display string) []string {
	var names []string
	for part := range strings.SplitSeq(display, ";") {
		if part = strings.TrimSpace(part); part != "" {
			names = append(names, part)
		}
	}
	return names
}

// withoutDisplayName removes the first match of name, which can itself contain
// semicolons.
func withoutDisplayName(names []string, name string) []string {
	parts := splitDisplayNames(name)
	for i := 0; len(parts) > 0 && i+len(parts) <= len(names); i++ {
		if slices.EqualFunc(names[i:i+len(parts)], parts, strings.EqualFold) {
			return slices.Delete(names, i, i+len(parts))
		}
	}
	return names
}

// writeQP writes s as quoted-printable text to dst.
// Lines longer than 76 characters are soft-wrapped with "=\r\n".
// Trailing whitespace before line breaks is encoded per RFC 2045 §6.7.
func writeQP(dst interface{ Write(p []byte) (int, error) }, s string) {
	const maxLine = 76
	var line strings.Builder

	encodeTrailingWS := func() {
		str := line.String()
		if len(str) == 0 {
			return
		}
		last := str[len(str)-1]
		if last == ' ' || last == '\t' {
			line.Reset()
			line.WriteString(str[:len(str)-1])
			fmt.Fprintf(&line, "=%02X", last)
		}
	}

	flush := func(soft bool) {
		if !soft {
			encodeTrailingWS()
		}
		if soft {
			_, _ = dst.Write([]byte(line.String() + "=\r\n"))
		} else {
			_, _ = dst.Write([]byte(line.String() + "\r\n"))
		}
		line.Reset()
	}

	for _, b := range []byte(s) {
		var encoded string
		switch {
		case b == '\r':
			continue
		case b == '\n':
			flush(false)
			continue
		case b == '=':
			encoded = "=3D"
		case b < 32 || b > 126:
			encoded = fmt.Sprintf("=%02X", b)
		default:
			encoded = string(rune(b))
		}

		if line.Len()+len(encoded) > maxLine {
			flush(true)
		}
		line.WriteString(encoded)
	}
	if line.Len() > 0 {
		flush(false)
	}
}
