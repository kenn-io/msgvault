package telegramsync

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegram"
	"go.kenn.io/msgvault/internal/vcard"
)

// mediaFetcher downloads the media of a history page while the page's file
// references are fresh.
type mediaFetcher struct {
	api      *tg.Client
	st       *store.Store
	sourceID int64
	dir      string
	policy   attachmentpolicy.Policy
	summary  *SyncSummary
}

type mediaItem struct {
	key   string // source message ID
	media tg.MessageMediaClass
	slot  *telegram.PendingMedia
}

type storedFile struct {
	path, hash string
	size       int64
}

// errStoreMedia reports that this machine could not keep a downloaded file.
var errStoreMedia = errors.New("store Telegram media")

func newMediaFetcher(api *tg.Client, st *store.Store, sourceID int64, opts SyncOptions, summary *SyncSummary) *mediaFetcher {
	if opts.NoMedia || opts.AttachmentsDir == "" {
		opts.MediaPolicy.DisabledReason = attachmentpolicy.SkipAccountPolicy
	}
	return &mediaFetcher{api: api, st: st, sourceID: sourceID, dir: opts.AttachmentsDir, policy: opts.MediaPolicy,
		summary: summary}
}

func (f *mediaFetcher) wants(pm *telegram.PendingMedia) bool {
	if f.policy.DisabledReason != "" {
		pm.State, pm.SkipReason = attachmentpolicy.StateSkipped, f.policy.DisabledReason
		return false
	}
	return true
}

// archived returns the archive IDs of the messages that are already stored.
func (f *mediaFetcher) archived(ctx context.Context, items []mediaItem) (map[string]int64, error) {
	keys := make([]string, len(items))
	for i, item := range items {
		keys[i] = item.key
	}
	return f.st.MessageExistsBatchContext(ctx, f.sourceID, keys)
}

// page downloads the media that the archive lacks for one stored page. before
// holds the messages that were archived before the page: a run that stopped in
// this page may already have stored part of their media.
func (f *mediaFetcher) page(ctx context.Context, items []mediaItem, before map[string]int64) error {
	ids, err := f.archived(ctx, items)
	if err != nil {
		return err
	}
	for _, item := range items {
		id, stored := ids[item.key]
		if !stored {
			continue // --limit stopped before this message
		}
		w := telegram.PendingMediaWrite(item.slot)
		_, existed := before[item.key]
		if existed {
			refs, err := f.st.MessageAttachmentsByPartKeyContext(ctx, id, w.SourcePartKey)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(refs, func(ref store.AttachmentRef) bool {
				return ref.ContentHash == "" && (ref.State == "" || ref.State == attachmentpolicy.StatePending)
			}) {
				continue
			}
			raw, err := f.st.GetMessageRawContext(ctx, id)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			var original tg.Message
			if original.Decode(&bin.Buffer{Buf: raw}) != nil || !sameMedia(original.Media, item.media) {
				continue
			}
		}
		if err := f.fetch(ctx, item.media, &w); err != nil {
			return err
		}
		// The cached views already hold a message archived earlier.
		if err := f.st.UpsertAttachmentRecordWithStats(ctx, id, w, existed); err != nil {
			return err
		}
	}
	return nil
}

// File references and access hashes can change when a page is read again.
func sameMedia(original, current tg.MessageMediaClass) bool {
	a, ok := mediaFile(original)
	if !ok {
		return false
	}
	b, ok := mediaFile(current)
	return ok && original.TypeID() == current.TypeID() && a.id == b.id && bytes.Equal(a.data, b.data)
}

// fetch downloads one file and records the outcome in w. It returns an error
// only when the sync has to stop.
func (f *mediaFetcher) fetch(ctx context.Context, media tg.MessageMediaClass, w *store.AttachmentWrite) error {
	file, ok := mediaFile(media)
	if !ok {
		w.State, w.SkipReason = attachmentpolicy.StateUnavailable, attachmentpolicy.SkipSourceUnavailable
		return nil
	}
	if reason := f.policy.Evaluate(attachmentpolicy.Conversation{}, file.size); reason != "" {
		w.State, w.SkipReason = attachmentpolicy.StateSkipped, reason
		if reason == attachmentpolicy.SkipSizeCap {
			w.Size = int64(attachmentpolicy.OversizeMarkerSize(f.policy.MaxBytes, file.size))
		}
		return nil
	}
	stored, err := f.store(ctx, file)
	flood, isFlood := errors.AsType[*FloodWaitError](err)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case isFlood:
		return flood
	case IsSessionRevoked(err), errors.Is(err, errStoreMedia), errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, export.ErrAttachmentTooLarge):
		w.State, w.SkipReason = attachmentpolicy.StateSkipped, attachmentpolicy.SkipSizeCap
		w.Size = int64(attachmentpolicy.OversizeMarkerSize(f.policy.MaxBytes, f.policy.MaxBytes+1))
		return nil
	case err != nil:
		f.summary.MediaFailed++
		w.State, w.SkipReason = attachmentpolicy.StateFailed, attachmentpolicy.SkipFetchFailure
		return nil //nolint:nilerr // the row records the failure and the sync continues
	}
	w.State, w.StoragePath, w.ContentHash, w.Size = attachmentpolicy.StateStored, stored.path, stored.hash, stored.size
	f.summary.MediaDownloaded++
	return nil
}

// boundedClient ends a download on errors that the downloader would retry
// without a limit. It returns a FLOOD_WAIT that the client middleware did not
// wait out as FloodWaitError. Near the deadline the rate limiter fails at once
// with DeadlineExceeded but keeps the slot it reserved, so each retry would
// also delay every later request by another second.
type boundedClient struct{ *tg.Client }

func (c boundedClient) UploadGetFile(ctx context.Context, req *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
	res, err := c.Client.UploadGetFile(ctx, req)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("telegram media download took too long: %v", err) //nolint:errorlint // the downloader retries a wrapped DeadlineExceeded
	}
	return res, asFloodWait(err)
}

// telegramFile is either a file location to download or bytes built locally.
type telegramFile struct {
	id       int64
	location tg.InputFileLocationClass
	size     int64
	data     []byte
}

// mediaFile returns false when there is no file to keep. That includes
// view-once and self-destructing media, which the sender meant to disappear.
func mediaFile(media tg.MessageMediaClass) (telegramFile, bool) {
	switch m := media.(type) {
	case *tg.MessageMediaPhoto:
		if m.TTLSeconds != 0 {
			return telegramFile{}, false
		}
		photo, ok := m.Photo.(*tg.Photo)
		if !ok {
			return telegramFile{}, false
		}
		size, kind := largestPhotoSize(photo.Sizes)
		if kind == "" {
			return telegramFile{}, false
		}
		return telegramFile{id: photo.ID, size: size, location: &tg.InputPhotoFileLocation{
			ID: photo.ID, AccessHash: photo.AccessHash, FileReference: photo.FileReference, ThumbSize: kind,
		}}, true
	case *tg.MessageMediaDocument:
		if m.TTLSeconds != 0 {
			return telegramFile{}, false
		}
		doc, ok := m.Document.(*tg.Document)
		if !ok {
			return telegramFile{}, false
		}
		return telegramFile{id: doc.ID, size: doc.Size, location: &tg.InputDocumentFileLocation{
			ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference,
		}}, true
	case *tg.MessageMediaContact:
		data := []byte(m.Vcard)
		if strings.TrimSpace(m.Vcard) == "" {
			data = contactVCard(m)
		}
		return telegramFile{size: int64(len(data)), data: data}, true
	}
	return telegramFile{}, false
}

func largestPhotoSize(sizes []tg.PhotoSizeClass) (int64, string) {
	var best, bestArea int64
	kind := ""
	for _, s := range sizes {
		var area, size int64
		var t string
		switch s := s.(type) {
		case *tg.PhotoSize:
			area, size, t = int64(s.W)*int64(s.H), int64(s.Size), s.Type
		case *tg.PhotoSizeProgressive:
			if len(s.Sizes) == 0 {
				continue
			}
			area, size, t = int64(s.W)*int64(s.H), int64(s.Sizes[len(s.Sizes)-1]), s.Type
		default:
			continue
		}
		if kind == "" || area > bestArea {
			best, bestArea, kind = size, area, t
		}
	}
	return best, kind
}

func contactVCard(m *tg.MessageMediaContact) []byte {
	escape := func(s string) string { return vcard.EscapeText(strings.ReplaceAll(s, "\r", "")) }
	first, last := escape(m.FirstName), escape(m.LastName)
	var b strings.Builder
	b.WriteString("BEGIN:VCARD\r\nVERSION:3.0\r\n")
	fmt.Fprintf(&b, "N:%s;%s;;;\r\n", last, first)
	fmt.Fprintf(&b, "FN:%s\r\n", strings.TrimSpace(first+" "+last))
	if m.PhoneNumber != "" {
		fmt.Fprintf(&b, "TEL:%s\r\n", escape(m.PhoneNumber))
	}
	b.WriteString("END:VCARD\r\n")
	return []byte(b.String())
}

// store streams a file into the attachment store, capped at the size limit.
func (f *mediaFetcher) store(ctx context.Context, file telegramFile) (storedFile, error) {
	ctx, cancel := context.WithTimeout(ctx, attachmentpolicy.DownloadTimeout(f.policy.MaxBytes))
	defer cancel()
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		out := &countingWriter{w: pw}
		var err error
		if file.location == nil {
			_, err = out.Write(file.data)
		} else {
			_, err = downloader.NewDownloader().Download(boundedClient{f.api}, file.location).Stream(ctx, out)
		}
		if err == nil && out.n < file.size {
			err = fmt.Errorf("short download, %d of %d bytes: %w", out.n, file.size, io.ErrUnexpectedEOF)
		}
		_ = pw.CloseWithError(err)
	}()
	source := &export.SourceReader{R: pr}
	path, hash, size, err := export.StoreAttachmentStream(ctx, f.dir, source, f.policy.MaxBytes)
	cancel()
	_ = pr.CloseWithError(errors.New("stop Telegram download"))
	<-done
	switch {
	case err == nil:
		return storedFile{path: path, hash: hash, size: size}, nil
	case errors.Is(err, export.ErrAttachmentTooLarge):
		return storedFile{}, err
	case source.Err != nil:
		return storedFile{}, asFloodWait(source.Err)
	case errors.Is(err, context.DeadlineExceeded):
		return storedFile{}, err
	default:
		return storedFile{}, fmt.Errorf("%w: %w", errStoreMedia, err)
	}
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
