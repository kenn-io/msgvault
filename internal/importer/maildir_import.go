package importer

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"
	"go.kenn.io/msgvault/internal/maildir"
	"go.kenn.io/msgvault/internal/store"
)

var (
	zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}
	xzMagic   = []byte{0xfd, '7', 'z', 'X', 'Z', 0x00}
	lz4Magic  = []byte{0x04, 0x22, 0x4d, 0x18}
)

// MaildirImportOptions configures a read-only Maildir archive import.
// CheckpointInterval defaults to 200 and MaxMessageBytes to 128 MiB.
type MaildirImportOptions = EMLImportOptions

// MaildirImportSummary reports Maildir import progress and recoverable errors.
type MaildirImportSummary = EMLImportSummary

// ImportMaildir archives delivered Maildir messages. Content hashes make
// filename/flag renames idempotent; duplicate copies accumulate archive labels.
// Import a stable snapshot rather than a mailbox being modified concurrently.
func ImportMaildir(ctx context.Context, st *store.Store, root string, opts MaildirImportOptions) (*MaildirImportSummary, error) {
	if opts.Identifier == "" {
		return nil, errors.New("identifier is required")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	// Confinement also protects against files replaced with external symlinks
	// between discovery and read.
	dir, err := os.OpenRoot(absRoot)
	if err != nil {
		return nil, fmt.Errorf("open Maildir root: %w", err)
	}
	defer func() { _ = dir.Close() }()
	return importRawDirectory(ctx, st, absRoot, opts, rawDirectoryLayout{
		sourceType: "maildir",
		discover: func(root string) ([]directoryMailbox, error) {
			boxes, err := maildir.Discover(root)
			result := make([]directoryMailbox, len(boxes))
			for i, box := range boxes {
				result[i] = directoryMailbox(box)
			}
			return result, err
		},
		labels: maildir.Flags,
		read: func(path string, maxBytes int64) ([]byte, bool, error) {
			rel, err := filepath.Rel(absRoot, path)
			if err != nil {
				return nil, false, err
			}
			info, err := dir.Lstat(rel)
			if err != nil {
				return nil, false, err
			}
			if !info.Mode().IsRegular() {
				return nil, false, errors.New("maildir message is not a regular file")
			}
			file, err := dir.Open(rel)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = file.Close() }()
			opened, err := file.Stat()
			if err != nil {
				return nil, false, err
			}
			if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
				return nil, false, errors.New("maildir message changed during import")
			}
			return readMaildirMessage(file, maxBytes)
		},
	})
}

// readMaildirMessage reads one Maildir message file, transparently decompressing
// Dovecot gzip-, zstd-, and bzip2-compressed messages while bounding output size.
// It returns transformed=true when the message was decompressed from disk.
func readMaildirMessage(r io.Reader, maxBytes int64) ([]byte, bool, error) {
	br := bufio.NewReader(r)
	header, err := br.Peek(64)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return nil, false, fmt.Errorf("peek maildir message header: %w", err)
	}
	switch {
	case len(header) >= 2 && header[0] == 0x1f && header[1] == 0x8b:
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, true, fmt.Errorf("decompress gzip maildir message: %w", err)
		}
		defer func() { _ = gz.Close() }()
		raw, err := readBoundedRawMessage(gz, maxBytes)
		if err != nil {
			return nil, true, err
		}
		if err := gz.Close(); err != nil {
			return nil, true, fmt.Errorf("decompress gzip maildir message: %w", err)
		}
		return raw, true, nil
	case len(header) >= 4 && bytes.Equal(header[:4], zstdMagic):
		dec, err := zstd.NewReader(br, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, true, fmt.Errorf("decompress zstd maildir message: %w", err)
		}
		defer dec.Close()
		raw, err := readBoundedRawMessage(dec, maxBytes)
		return raw, true, err
	case isBzip2Header(header):
		raw, err := readBoundedRawMessage(bzip2.NewReader(br), maxBytes)
		return raw, true, err
	case len(header) >= 6 && bytes.Equal(header[:6], xzMagic):
		return nil, true, errors.New("maildir message is compressed with unsupported xz format")
	case len(header) >= 4 && bytes.Equal(header[:4], lz4Magic):
		return nil, true, errors.New("maildir message is compressed with unsupported lz4 format")
	default:
		raw, err := readBoundedRawMessage(br, maxBytes)
		return raw, false, err
	}
}

func isBzip2Header(header []byte) bool {
	if len(header) < 4 || header[0] != 'B' || header[1] != 'Z' || header[2] != 'h' || header[3] < '1' || header[3] > '9' {
		return false
	}
	// Preserve ordinary RFC 5322 headers whose field name happens to start
	// with "BZh[1-9]" (e.g. "BZh9: value" or "BZh9-Tag: value").
	return !looksLikeHeaderFieldName(header)
}

func looksLikeHeaderFieldName(b []byte) bool {
	for i, c := range b {
		if c == ':' {
			return i > 0
		}
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return false
}
