package mime

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/textproto"
	"sort"
)

// transportHeaders vary across otherwise-identical copies of the same email.
var transportHeaders = map[string]bool{
	"Received":                   true,
	"Delivered-To":               true,
	"Return-Path":                true,
	"X-Received":                 true,
	"X-Gmail-Labels":             true,
	"X-Gmail-Received":           true,
	"X-Google-Smtp-Source":       true,
	"X-Gm-Message-State":         true,
	"Authentication-Results":     true,
	"Dkim-Signature":             true,
	"Arc-Seal":                   true,
	"Arc-Message-Signature":      true,
	"Arc-Authentication-Results": true,
	"X-Google-Dkim-Signature":    true,
	"X-Forwarded-To":             true,
	"X-Forwarded-For":            true,
	"X-Original-To":              true,
	"X-Apple-Mail-Labels":        true,
}

// NormalizeRawMIME strips transport/export-specific headers before hashing.
func NormalizeRawMIME(raw []byte) []byte {
	crlfEnd := bytes.Index(raw, []byte("\r\n\r\n"))
	lfEnd := bytes.Index(raw, []byte("\n\n"))
	headerEnd := -1
	switch {
	case crlfEnd >= 0 && lfEnd >= 0:
		headerEnd = min(crlfEnd, lfEnd)
	case crlfEnd >= 0:
		headerEnd = crlfEnd
	case lfEnd >= 0:
		headerEnd = lfEnd
	}
	if headerEnd == -1 {
		return raw
	}

	headerSection := raw[:headerEnd]
	// Find the start of the actual body after the blank line.
	var bodyStart int
	switch {
	case bytes.HasPrefix(raw[headerEnd:], []byte("\r\n\r\n")):
		bodyStart = headerEnd + 4
	case bytes.HasPrefix(raw[headerEnd:], []byte("\n\n")):
		bodyStart = headerEnd + 2
	default:
		return raw
	}
	body := raw[bodyStart:]

	// Copy headerSection before appending to avoid mutating the
	// underlying raw buffer (headerSection is a sub-slice of raw).
	hdrBuf := make([]byte, len(headerSection)+4)
	copy(hdrBuf, headerSection)
	copy(hdrBuf[len(headerSection):], "\r\n\r\n")
	reader := textproto.NewReader(bufio.NewReader(bytes.NewReader(hdrBuf)))
	mimeHeader, err := reader.ReadMIMEHeader()
	if err != nil {
		return raw
	}

	var kept []string
	for key := range mimeHeader {
		if !transportHeaders[textproto.CanonicalMIMEHeaderKey(key)] {
			kept = append(kept, key)
		}
	}
	sort.Strings(kept)

	var buf bytes.Buffer
	for _, key := range kept {
		for _, val := range mimeHeader[key] {
			fmt.Fprintf(&buf, "%s: %s\n", key, val)
		}
	}
	buf.WriteString("\n") // canonical header/body separator
	buf.Write(body)
	return buf.Bytes()
}

// ContentHash hashes decoded MIME using the same rules as deduplication.
// Line breaks at the end do not count: mail files add their own, and archived
// mbox mail may include the blank line that ended its entry.
func ContentHash(raw []byte) string {
	h := sha256.Sum256(bytes.TrimRight(NormalizeRawMIME(raw), "\r\n"))
	return hex.EncodeToString(h[:])
}

// NormalizedRawMIMEHash hashes a stored MIME record after decompression.
func NormalizedRawMIMEHash(raw []byte, compression string) (string, error) {
	raw, err := DecodeRawMIME(raw, compression)
	if err != nil {
		return "", err
	}
	return ContentHash(raw), nil
}

// DecodeRawMIME decompresses a stored MIME record.
func DecodeRawMIME(raw []byte, compression string) ([]byte, error) {
	if compression == "zlib" {
		r, err := zlib.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("open zlib raw MIME: %w", err)
		}
		decompressed, readErr := io.ReadAll(r)
		closeErr := r.Close()
		if readErr != nil {
			return nil, fmt.Errorf("decompress raw MIME: %w", readErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close zlib raw MIME: %w", closeErr)
		}
		raw = decompressed
	}
	return raw, nil
}
