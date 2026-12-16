package telegramsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegram"
	"go.kenn.io/msgvault/internal/vcard"
)

// mediaFetcher downloads the media of messages that a history page stored.
// Their file references are fresh, so no refetch is needed.
type mediaFetcher struct {
	api      *tg.Client
	st       *store.Store
	sourceID int64
	dir      string
	policy   attachmentpolicy.Policy
	noMedia  bool
	summary  *SyncSummary
}

type mediaItem struct {
	msg *tg.Message
	pm  *telegram.PendingMedia
}

func newMediaFetcher(api *tg.Client, st *store.Store, sourceID int64, opts SyncOptions, summary *SyncSummary) *mediaFetcher {
	return &mediaFetcher{api: api, st: st, sourceID: sourceID, dir: opts.AttachmentsDir, policy: opts.MediaPolicy,
		noMedia: opts.NoMedia || opts.AttachmentsDir == "", summary: summary}
}

func (f *mediaFetcher) wants(pm *telegram.PendingMedia) bool {
	if f.policy.DisabledReason != "" {
		pm.State, pm.SkipReason = attachmentpolicy.StateSkipped, f.policy.DisabledReason
		return false
	}
	return !f.noMedia
}

func (f *mediaFetcher) page(ctx context.Context, peer string, items []mediaItem, inserted map[string]int64) error {
	for _, item := range items {
		if id, ok := inserted[peer+":"+strconv.Itoa(item.msg.ID)]; ok {
			if err := f.message(ctx, id, item); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *mediaFetcher) message(ctx context.Context, messageID int64, item mediaItem) error {
	w := telegram.PendingMediaWrite(item.pm)
	file, ok := mediaFile(item.msg.Media)
	if !ok {
		return f.write(ctx, messageID, w, attachmentpolicy.StateUnavailable, attachmentpolicy.SkipSourceUnavailable)
	}
	if reason := f.policy.Evaluate(attachmentpolicy.Conversation{}, file.size); reason != "" {
		if reason == attachmentpolicy.SkipSizeCap {
			w.Size = int64(attachmentpolicy.OversizeMarkerSize(f.policy.MaxBytes, file.size))
		}
		return f.write(ctx, messageID, w, attachmentpolicy.StateSkipped, reason)
	}
	storagePath, hash, size, err := f.store(ctx, file)
	switch {
	case errors.Is(err, export.ErrAttachmentTooLarge):
		w.Size = int64(attachmentpolicy.OversizeMarkerSize(f.policy.MaxBytes, f.policy.MaxBytes+1))
		return f.write(ctx, messageID, w, attachmentpolicy.StateSkipped, attachmentpolicy.SkipSizeCap)
	case err != nil:
		if err := fatalMediaError(ctx, err); err != nil {
			return err
		}
		f.summary.MediaFailed++
		return f.write(ctx, messageID, w, attachmentpolicy.StateFailed, attachmentpolicy.SkipFetchFailure)
	}
	w.StoragePath, w.ContentHash, w.Size = storagePath, hash, size
	if err := f.write(ctx, messageID, w, attachmentpolicy.StateStored, ""); err != nil {
		return err
	}
	f.summary.MediaDownloaded++
	return nil
}

var ErrMediaStorage = errors.New("store Telegram media")

func storageError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrMediaStorage, err)
}

func fatalMediaError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if _, ok := errors.AsType[*FloodWaitError](err); ok || IsSessionRevoked(err) || errors.Is(err, ErrMediaStorage) {
		return err
	}
	return nil
}

func (f *mediaFetcher) write(ctx context.Context, messageID int64, w store.AttachmentWrite, state attachmentpolicy.DownloadState, reason attachmentpolicy.SkipReason) error {
	w.State, w.SkipReason = state, reason
	return storageError(f.st.UpsertAttachmentRecordWithStats(ctx, messageID, w, false))
}

// noFloodSleep returns a FLOOD_WAIT that the client middleware did not wait
// out as FloodWaitError, so the downloader does not sleep through it.
type noFloodSleep struct{ *tg.Client }

func (c noFloodSleep) UploadGetFile(ctx context.Context, req *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
	res, err := c.Client.UploadGetFile(ctx, req)
	return res, asFloodWait(err)
}

// telegramFile is either a file location to download or bytes built locally.
type telegramFile struct {
	location tg.InputFileLocationClass
	size     int64
	data     []byte
}

func mediaFile(media tg.MessageMediaClass) (telegramFile, bool) {
	switch m := media.(type) {
	case *tg.MessageMediaPhoto:
		photo, ok := m.Photo.(*tg.Photo)
		if !ok {
			return telegramFile{}, false
		}
		size, kind := largestPhotoSize(photo.Sizes)
		if kind == "" {
			return telegramFile{}, false
		}
		return telegramFile{size: size, location: &tg.InputPhotoFileLocation{
			ID: photo.ID, AccessHash: photo.AccessHash, FileReference: photo.FileReference, ThumbSize: kind,
		}}, true
	case *tg.MessageMediaDocument:
		doc, ok := m.Document.(*tg.Document)
		if !ok {
			return telegramFile{}, false
		}
		return telegramFile{size: doc.Size, location: &tg.InputDocumentFileLocation{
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
func (f *mediaFetcher) store(ctx context.Context, file telegramFile) (string, string, int64, error) {
	limit := f.policy.MaxBytes
	if file.location == nil {
		path, hash, size, err := export.StoreAttachmentStream(ctx, f.dir, bytes.NewReader(file.data), limit)
		if err != nil && !errors.Is(err, export.ErrAttachmentTooLarge) {
			err = storageError(err)
		}
		return path, hash, size, err
	}
	ctx, cancel := context.WithTimeout(ctx, attachmentpolicy.DownloadTimeout(limit))
	defer cancel()
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		out := &countingWriter{w: pw}
		_, err := downloader.NewDownloader().Download(noFloodSleep{f.api}, file.location).Stream(ctx, out)
		if err == nil && out.n < file.size {
			err = fmt.Errorf("short download, %d of %d bytes: %w", out.n, file.size, io.ErrUnexpectedEOF)
		}
		_ = pw.CloseWithError(err)
	}()
	source := &export.SourceReader{R: pr}
	path, hash, size, err := export.StoreAttachmentStream(ctx, f.dir, source, limit)
	cancel()
	_ = pr.CloseWithError(errors.New("stop Telegram download"))
	<-done
	switch {
	case err == nil:
		return path, hash, size, nil
	case errors.Is(err, export.ErrAttachmentTooLarge):
		return "", "", 0, err
	case source.Err != nil:
		return "", "", 0, asFloodWait(source.Err)
	default:
		return "", "", 0, storageError(err)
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
