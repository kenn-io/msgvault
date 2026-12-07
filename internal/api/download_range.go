package api

import (
	"cmp"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// serveDownload writes content, which is size bytes long and has the SHA-256
// contentHash, as the response body. A client can ask for one byte range of
// it, so a download that broke can continue from the bytes already received
// and a media player can seek. The hash is the entity tag: a client that
// sends it in If-Range continues only while the content is still the same.
//
// It returns the error that stopped reading content. An error writing to the
// client is not returned, because the client is the one that went away.
func serveDownload(w http.ResponseWriter, r *http.Request, content io.Reader, size int64, contentHash string) error {
	if strings.Contains(r.Header.Get("Range"), ",") {
		// Several ranges in one response need the content read out of order,
		// which a stream cannot do. A server may answer with the whole body.
		r = r.Clone(r.Context())
		r.Header.Del("Range")
	}
	w.Header().Set("ETag", `"`+contentHash+`"`)
	body := &downloadBody{content: content, size: size}
	// Storage that can seek reaches a range without reading what is before it.
	if seeker, ok := content.(io.Seeker); ok {
		body.seeker = seeker
	}
	http.ServeContent(w, r, "", time.Time{}, body)
	return body.err
}

// downloadBody lets http.ServeContent serve a byte range of content. It
// answers the size query without reading, and reaches the start of a range
// by seeking when the content can seek and by discarding the bytes before it
// otherwise.
type downloadBody struct {
	content io.Reader
	seeker  io.Seeker
	size    int64
	// next is the offset the next Read starts at. consumed is how far into
	// the content the reader is.
	next, consumed int64
	// err is the first error reading content.
	err error
}

func (b *downloadBody) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += b.next
	case io.SeekEnd:
		offset += b.size
	default:
		return 0, errors.New("download: invalid seek origin")
	}
	if offset < 0 {
		return 0, errors.New("download: seek before the start")
	}
	b.next = offset
	return offset, nil
}

func (b *downloadBody) Read(p []byte) (int, error) {
	if err := b.reach(); err != nil {
		b.err = cmp.Or(b.err, err)
		return 0, err
	}
	n, err := b.content.Read(p)
	b.consumed += int64(n)
	b.next = b.consumed
	if err != nil && !errors.Is(err, io.EOF) {
		b.err = cmp.Or(b.err, err)
	}
	return n, err
}

// reach moves the content to the offset the next Read starts at.
func (b *downloadBody) reach() error {
	switch {
	case b.next == b.consumed:
		return nil
	case b.seeker != nil:
		if _, err := b.seeker.Seek(b.next, io.SeekStart); err != nil {
			return err
		}
		b.consumed = b.next
		return nil
	case b.next < b.consumed:
		return errors.New("download: content cannot be read backward")
	}
	skipped, err := io.CopyN(io.Discard, b.content, b.next-b.consumed)
	b.consumed += skipped
	return err
}
