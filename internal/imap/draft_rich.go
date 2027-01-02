// Adapted from unstaticlabs/msgvault (Elio, commit 60e8b26ac7c862e178311a33f5c0c59e989d727f).

package imap

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"strings"
	"time"

	msgmime "go.kenn.io/msgvault/internal/mime"
)

type richDraftBody struct {
	plain, formatted, originalPlain, originalHTML string
	foundPlain, foundHTML                         bool
}

// renderRichDraft edits the existing plain and HTML alternatives together.
func renderRichDraft(envelope plainTextEnvelope, body string, now time.Time, currentRaw []byte, original io.Reader, mediaType string, params map[string]string) (ReplyDraft, error) {
	if err := validatePlainTextEnvelope(envelope); err != nil {
		return ReplyDraft{}, err
	}
	if params["boundary"] == "" {
		return ReplyDraft{}, errors.New("draft replacement does not support a message without matching plain-text and HTML alternatives")
	}
	source, err := io.ReadAll(original)
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("read draft MIME: %w", err)
	}
	// Read the exact plain and HTML parts that update.multipart will replace.
	// The envelope parser may synthesize text from HTML or pick a different HTML
	// part than multipart/related's start root.
	probe := &richDraftBody{}
	if err := probe.multipart(nil, bytes.NewReader(source), mediaType, params["boundary"], params["start"], 0); err != nil {
		return ReplyDraft{}, err
	}
	if !probe.foundPlain || !probe.foundHTML || probe.originalHTML == "" {
		return ReplyDraft{}, errors.New("draft replacement does not support a message without matching plain-text and HTML alternatives")
	}
	richHTML, err := editDraftHTML(probe.originalHTML, probe.originalPlain, body)
	if err != nil {
		return ReplyDraft{}, err
	}
	update := &richDraftBody{plain: body, formatted: richHTML}
	var content bytes.Buffer
	writer := multipart.NewWriter(&content)
	oldBoundary := params["boundary"]
	params["boundary"] = writer.Boundary()
	if err := update.multipart(writer, bytes.NewReader(source), mediaType, oldBoundary, params["start"], 0); err != nil {
		return ReplyDraft{}, err
	}
	var raw bytes.Buffer
	if err := writeRichHeaders(&raw, currentRaw, now, envelope.MessageID, mime.FormatMediaType(mediaType, params)); err != nil {
		return ReplyDraft{}, err
	}
	raw.Write(content.Bytes())
	parsedReplacement, err := msgmime.Parse(raw.Bytes())
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("parse rich replacement: %w", err)
	}
	if parsedReplacement.Incomplete {
		return ReplyDraft{}, errors.New("rich replacement MIME has severe parse errors")
	}
	return ReplyDraft{Raw: raw.Bytes(), Parsed: parsedReplacement}, nil
}

func decodeRichDraftLeaf(part *multipart.Part, defaultType string) (*msgmime.Message, error) {
	encoded, err := io.ReadAll(part)
	if err != nil {
		return nil, fmt.Errorf("read draft alternative: %w", err)
	}
	var leaf bytes.Buffer
	if ct := part.Header.Get("Content-Type"); ct != "" {
		fmt.Fprintf(&leaf, "Content-Type: %s\r\n", ct)
	} else {
		fmt.Fprintf(&leaf, "Content-Type: %s\r\n", defaultType)
	}
	if cte := part.Header.Get("Content-Transfer-Encoding"); cte != "" {
		fmt.Fprintf(&leaf, "Content-Transfer-Encoding: %s\r\n", cte)
	}
	leaf.WriteString("\r\n")
	leaf.Write(encoded)
	parsed, err := msgmime.Parse(leaf.Bytes())
	if err != nil {
		return nil, fmt.Errorf("parse draft alternative: %w", err)
	}
	if parsed.Incomplete {
		return nil, errors.New("draft alternative has severe parse errors")
	}
	return parsed, nil
}

// Keep the client's unrelated headers, including threading and custom headers.
func writeRichHeaders(out *bytes.Buffer, raw []byte, now time.Time, messageID, contentType string) error {
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	head, _, ok := strings.Cut(normalized, "\n\n")
	if !ok {
		return errors.New("draft has no header separator")
	}
	skip := false
	hasMIMEVersion := false
	for line := range strings.SplitSeq(head, "\n") {
		if !validHeaderValue(strings.ReplaceAll(line, "\t", " ")) {
			return errors.New("invalid draft header")
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			if !skip {
				fmt.Fprintf(out, "%s\r\n", line)
			}
			continue
		}
		name, _, ok := strings.Cut(line, ":")
		if !ok || name == "" || strings.ContainsAny(name, " \t") {
			return errors.New("invalid draft header")
		}
		if strings.EqualFold(name, "MIME-Version") {
			hasMIMEVersion = true
		}
		lowerName := strings.ToLower(name)
		switch lowerName {
		case "date", "message-id", "content-type", "content-transfer-encoding", "content-length", "content-md5", "dkim-signature", "received", "authentication-results", "x-google-dkim-signature", "domainkey-signature", "return-path", "delivered-to":
			skip = true
		default:
			skip = strings.HasPrefix(lowerName, "arc-")
		}
		if !skip {
			fmt.Fprintf(out, "%s\r\n", line)
		}
	}
	if !hasMIMEVersion {
		out.WriteString("MIME-Version: 1.0\r\n")
	}
	fmt.Fprintf(out, "Date: %s\r\nMessage-ID: <%s>\r\nContent-Type: %s\r\n\r\n", now.UTC().Format(time.RFC1123Z), messageID, contentType)
	return nil
}

func hasClosingBoundary(raw []byte, boundary string) bool {
	marker := "--" + boundary + "--"
	for line := range strings.SplitSeq(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if rest, ok := strings.CutPrefix(line, marker); ok && strings.Trim(rest, " \t") == "" {
			return true
		}
	}
	return false
}

// Only the primary body of mixed/related messages is editable. File and inline
// resource parts keep their original transfer-encoded bytes and MIME headers.
func (u *richDraftBody) multipart(w *multipart.Writer, src io.Reader, mediaType, boundary, rootID string, depth int) error {
	if depth > 3 {
		return errors.New("draft MIME nesting is unsupported")
	}
	raw, err := io.ReadAll(src)
	if err != nil {
		return fmt.Errorf("read rich draft multipart: %w", err)
	}
	r := multipart.NewReader(bytes.NewReader(raw), boundary)
	count, roots := 0, 0
	for index := 0; ; index++ {
		part, err := r.NextRawPart()
		// mime/multipart wraps io.EOF on truncated input; only unwrapped io.EOF
		// indicates a valid closing boundary.
		if errors.Is(err, io.EOF) && errors.Unwrap(err) == nil {
			break
		}
		if err != nil {
			return fmt.Errorf("read rich draft part: %w", err)
		}
		count++
		for _, key := range []string{"Content-Type", "Content-Disposition", "Content-Transfer-Encoding", "Content-ID"} {
			if len(part.Header.Values(key)) > 1 {
				return errors.New("duplicate draft MIME header")
			}
		}
		typ, params := "text/plain", map[string]string{}
		if len(part.Header.Values("Content-Type")) > 0 {
			var typeErr error
			typ, params, typeErr = mime.ParseMediaType(part.Header.Get("Content-Type"))
			if typeErr != nil {
				return fmt.Errorf("invalid draft MIME content type: %w", typeErr)
			}
		}
		disp := ""
		if value := part.Header.Get("Content-Disposition"); value != "" {
			var dispErr error
			disp, _, dispErr = mime.ParseMediaType(value)
			if dispErr != nil {
				return fmt.Errorf("invalid draft MIME disposition: %w", dispErr)
			}
		}
		primary := index == 0
		if mediaType == "multipart/related" && rootID != "" {
			primary = part.Header.Get("Content-ID") == rootID
		}
		if primary {
			roots++
		}
		body := disp != "attachment" && part.FileName() == "" && params["name"] == "" && (mediaType == "multipart/alternative" || primary)
		if mediaType == "multipart/alternative" && (!body || (typ != "text/plain" && typ != "text/html" && typ != "multipart/related")) {
			return errors.New("unsupported draft alternative")
		}
		if (mediaType == "multipart/mixed" || mediaType == "multipart/related") && !primary && disp != "attachment" && part.FileName() == "" && params["name"] == "" && (typ == "text/plain" || typ == "text/html" || strings.HasPrefix(typ, "multipart/")) {
			return errors.New("ambiguous draft body part")
		}
		if primary && mediaType == "multipart/mixed" && (!body || typ != "multipart/alternative" && typ != "multipart/related") {
			return errors.New("unsupported draft body")
		}
		if primary && mediaType == "multipart/related" && (!body || typ != "text/html" && typ != "multipart/alternative") {
			return errors.New("unsupported related draft body")
		}
		var replacement *string
		if body && mediaType == "multipart/alternative" && typ == "text/plain" {
			if u.foundPlain {
				return errors.New("multiple plain-text draft alternatives")
			}
			if w == nil {
				parsed, err := decodeRichDraftLeaf(part, "text/plain; charset=us-ascii")
				if err != nil {
					return err
				}
				u.originalPlain = parsed.BodyText
			}
			u.foundPlain = true
			replacement = &u.plain
		}
		if body && (mediaType == "multipart/alternative" || mediaType == "multipart/related") && typ == "text/html" {
			if u.foundHTML {
				return errors.New("multiple HTML draft alternatives")
			}
			if w == nil {
				parsed, err := decodeRichDraftLeaf(part, "text/html; charset=us-ascii")
				if err != nil {
					return err
				}
				u.originalHTML = parsed.BodyHTML
			}
			u.foundHTML = true
			replacement = &u.formatted
		}
		if replacement != nil && w != nil {
			delete(params, "format")
			delete(params, "delsp")
			params["charset"] = "utf-8"
			part.Header.Set("Content-Type", mime.FormatMediaType(typ, params))
			part.Header.Set("Content-Transfer-Encoding", "quoted-printable")
			part.Header.Del("Content-MD5")
			part.Header.Del("Content-Length")
		}
		// A fresh delimiter keeps text that looks like an old MIME boundary editable.
		nested := body && (typ == "multipart/alternative" || typ == "multipart/related")
		if nested && params["boundary"] == "" {
			return errors.New("missing draft MIME boundary")
		}
		if nested {
			switch strings.ToLower(part.Header.Get("Content-Transfer-Encoding")) {
			case "", "7bit", "8bit", "binary":
			default:
				return errors.New("unsupported multipart transfer encoding")
			}
		}
		oldBoundary := params["boundary"]
		var subBody bytes.Buffer
		if nested {
			var inner *multipart.Writer
			if w != nil {
				inner = multipart.NewWriter(&subBody)
				params["boundary"] = inner.Boundary()
				part.Header.Set("Content-Type", mime.FormatMediaType(typ, params))
			}
			if err := u.multipart(inner, part, typ, oldBoundary, params["start"], depth+1); err != nil {
				return err
			}
		}
		if w == nil {
			continue
		}
		// Make the MIME default explicit so the shared parser retains file parts
		// that arrived without a Content-Type header.
		if len(part.Header.Values("Content-Type")) == 0 {
			part.Header.Set("Content-Type", "text/plain; charset=us-ascii")
		}
		out, err := w.CreatePart(part.Header)
		if err != nil {
			return fmt.Errorf("create rich draft MIME part: %w", err)
		}
		switch {
		case replacement != nil:
			err = writeQuotedPrintable(out, *replacement)
		case nested:
			_, err = subBody.WriteTo(out)
		default:
			_, err = io.Copy(out, part)
		}
		if err != nil {
			return err
		}
	}
	if count == 0 {
		return errors.New("draft replacement does not support a message without matching plain-text and HTML alternatives")
	}
	if !hasClosingBoundary(raw, boundary) {
		return errors.New("truncated draft MIME multipart")
	}
	if roots != 1 {
		return errors.New("ambiguous draft MIME root")
	}
	if mediaType == "multipart/alternative" && count != 2 {
		return errors.New("draft must have two alternatives")
	}
	if w != nil {
		if err := w.Close(); err != nil {
			return fmt.Errorf("close rich draft MIME: %w", err)
		}
	}
	return nil
}
