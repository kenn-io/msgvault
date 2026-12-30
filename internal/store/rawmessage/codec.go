// Package rawmessage encodes and compares archived message payloads.
package rawmessage

import (
	"bytes"
	"compress/zlib"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"sync"
)

var rawZlibWriterPool = sync.Pool{
	New: func() any { return zlib.NewWriter(io.Discard) },
}

// Encoder reuses a compressor for one message or a whole batch.
// Release returns it to the pool when the caller finishes writing.
type Encoder struct {
	writer *zlib.Writer
}

func (e *Encoder) Release() {
	if e.writer != nil {
		e.writer.Reset(io.Discard)
		rawZlibWriterPool.Put(e.writer)
		e.writer = nil
	}
}

func (e *Encoder) Compress(dst *bytes.Buffer, rawData []byte) error {
	w := e.writer
	if w == nil {
		if pooled, ok := rawZlibWriterPool.Get().(*zlib.Writer); ok {
			w = pooled
		} else {
			w = zlib.NewWriter(dst)
		}
		e.writer = w
	}
	dst.Reset()
	w.Reset(dst)
	if _, err := w.Write(rawData); err != nil {
		return fmt.Errorf("compress: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("close compressor: %w", err)
	}
	return nil
}

// ErrInvalid marks raw message data that cannot be decompressed.
var ErrInvalid = errors.New("invalid message raw data")

func Decode(compressed []byte, compression sql.NullString) ([]byte, error) {
	if !compression.Valid || compression.String != "zlib" {
		return compressed, nil
	}
	r, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("%w: zlib reader: %w", ErrInvalid, err)
	}
	data, readErr := io.ReadAll(r)
	closeErr := r.Close()
	if readErr != nil {
		return nil, fmt.Errorf("%w: read zlib data: %w", ErrInvalid, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("%w: close zlib reader: %w", ErrInvalid, closeErr)
	}
	return data, nil
}

// DecodeArchived inflates a zlib-compressed archived payload.
func DecodeArchived(messageID int64, raw []byte, compression sql.NullString) ([]byte, error) {
	if !compression.Valid || compression.String != "zlib" {
		return raw, nil
	}
	r, err := zlib.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("zlib reader for message %d: %w", messageID, err)
	}
	defer func() { _ = r.Close() }()
	raw, err = io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("decompress message %d: %w", messageID, err)
	}
	return raw, nil
}

// DecodeBounded decompresses at most maxBytes of a stored raw
// record. Decompression is capped with an io.LimitReader of maxBytes+1, so a
// stream larger than the cap is detected without materializing it, and the
// caller-supplied tooLargeErr is returned instead. bytesRead reports how many
// decompressed bytes were consumed before the cap or stream end.
func DecodeBounded(
	compressed []byte,
	compression sql.NullString,
	maxBytes int64,
	tooLargeErr error,
) ([]byte, int64, error) {
	if maxBytes <= 0 {
		return nil, 0, tooLargeErr
	}
	if !compression.Valid || compression.String != "zlib" {
		if int64(len(compressed)) > maxBytes {
			return nil, maxBytes + 1, tooLargeErr
		}
		return compressed, int64(len(compressed)), nil
	}
	reader, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, 0, fmt.Errorf("zlib reader: %w", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	closeErr := reader.Close()
	bytesRead := int64(len(data))
	if bytesRead > maxBytes {
		return nil, bytesRead, tooLargeErr
	}
	if readErr != nil {
		return nil, bytesRead, readErr
	}
	if closeErr != nil {
		return nil, bytesRead, fmt.Errorf("close zlib reader: %w", closeErr)
	}
	return data, bytesRead, nil
}

var ErrHeaderTooLarge = errors.New("sender repair MIME header exceeds decode limit")

func DecodeHeader(
	encoded []byte,
	compression sql.NullString,
	maxBytes int64,
) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, ErrHeaderTooLarge
	}
	var reader io.ReadCloser
	if compression.Valid && compression.String == "zlib" {
		zlibReader, err := zlib.NewReader(bytes.NewReader(encoded))
		if err != nil {
			return nil, fmt.Errorf("zlib reader: %w", err)
		}
		reader = zlibReader
	} else {
		reader = io.NopCloser(bytes.NewReader(encoded))
	}
	prefix, readErr := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	closeErr := reader.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close raw MIME reader: %w", closeErr)
	}
	if end := HeaderEnd(prefix); end > 0 {
		return prefix[:end], nil
	}
	if int64(len(prefix)) > maxBytes {
		return nil, ErrHeaderTooLarge
	}
	return prefix, nil
}

func HeaderEnd(raw []byte) int {
	if idx := bytes.Index(raw, []byte("\r\n\r\n")); idx >= 0 {
		return idx + len("\r\n\r\n")
	}
	if idx := bytes.Index(raw, []byte("\n\n")); idx >= 0 {
		return idx + len("\n\n")
	}
	return 0
}
