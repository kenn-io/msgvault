// Adapted from unstaticlabs/msgvault (Elio, commit 60e8b26ac7c862e178311a33f5c0c59e989d727f).
// Copyright (c) 2025-2026 Wes McKinney
// MIT License: see draft_rich_LICENSE for permission and warranty terms.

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
	plain, formatted, originalPlain string
	foundPlain, foundHTML           bool
}

// renderRichDraft edits the existing plain and HTML alternatives together.
func renderRichDraft(envelope plainTextEnvelope, body string, now time.Time, currentRaw []byte, original io.Reader, mediaType string, params map[string]string, parsed *msgmime.Message) (ReplyDraft, error) {
	if err := validatePlainTextEnvelope(envelope); err != nil {
		return ReplyDraft{}, err
	}
	if parsed.BodyHTML == "" || params["boundary"] == "" {
		return ReplyDraft{}, errors.New("draft replacement does not support a message without matching plain-text and HTML alternatives")
	}
	source, err := io.ReadAll(original)
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("read draft MIME: %w", err)
	}
	// Read the actual plain part. The envelope parser may synthesize text
	// from HTML when the explicit plain alternative is empty.
	probe := &richDraftBody{}
	if err := probe.multipart(nil, bytes.NewReader(source), mediaType, params["boundary"], params["start"], 0); err != nil {
		return ReplyDraft{}, err
	}
	if !probe.foundPlain || !probe.foundHTML {
		return ReplyDraft{}, errors.New("draft replacement does not support a message without matching plain-text and HTML alternatives")
	}
	richHTML, err := editDraftHTML(parsed.BodyHTML, probe.originalPlain, body)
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
	return ReplyDraft{Raw: raw.Bytes(), Parsed: parsedReplacement}, nil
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

// Only the primary body of mixed/related messages is editable. File and inline
// resource parts keep their original transfer-encoded bytes and MIME headers.
func (u *richDraftBody) multipart(w *multipart.Writer, src io.Reader, mediaType, boundary, rootID string, depth int) error {
	if depth > 3 {
		return errors.New("draft MIME nesting is unsupported")
	}
	r := multipart.NewReader(src, boundary)
	count, roots := 0, 0
	for index := 0; ; index++ {
		part, err := r.NextRawPart()
		if errors.Is(err, io.EOF) {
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
		if mediaType == "multipart/mixed" && !primary && disp != "attachment" && part.FileName() == "" && params["name"] == "" && part.Header.Get("Content-ID") == "" && (typ == "text/plain" || typ == "text/html" || strings.HasPrefix(typ, "multipart/")) {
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
				encoded, err := io.ReadAll(part)
				if err != nil {
					return fmt.Errorf("read plain draft alternative: %w", err)
				}
				var leaf bytes.Buffer
				fmt.Fprintf(&leaf, "Content-Type: %s\r\nContent-Transfer-Encoding: %s\r\n\r\n", part.Header.Get("Content-Type"), part.Header.Get("Content-Transfer-Encoding"))
				leaf.Write(encoded)
				parsed, err := msgmime.Parse(leaf.Bytes())
				if err != nil {
					return fmt.Errorf("parse plain draft alternative: %w", err)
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
	if count == 0 || roots != 1 {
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
