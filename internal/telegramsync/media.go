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

func newMediaFetcher(api *tg.Client, st *store.Store, sourceID int64, opts SyncOptions, summary *SyncSummary) *mediaFetcher {
	return &mediaFetcher{api: api, st: st, sourceID: sourceID, dir: opts.AttachmentsDir, policy: opts.MediaPolicy,
		noMedia: opts.NoMedia || opts.AttachmentsDir == "", summary: summary}
}

func (f *mediaFetcher) maxBytes() int64 {
	if f.policy.MaxBytes > 0 {
		return f.policy.MaxBytes
	}
	return attachmentpolicy.DefaultChatMaxBytes
}

func (f *mediaFetcher) archived(ctx context.Context, peer string, messages []*tg.Message) ([]string, map[string]int64, error) {
	keys := make([]string, 0, len(messages))
	for _, msg := range messages {
		keys = append(keys, peer+":"+strconv.Itoa(msg.ID))
	}
	ids, err := f.st.MessageExistsBatchContext(ctx, f.sourceID, keys)
	return keys, ids, storageError(err)
}

func (f *mediaFetcher) unarchived(ctx context.Context, peer string, messages []*tg.Message) ([]*tg.Message, error) {
	if f.noMedia || len(messages) == 0 {
		return nil, nil
	}
	keys, ids, err := f.archived(ctx, peer, messages)
	if err != nil {
		return nil, err
	}
	var out []*tg.Message
	for i, msg := range messages {
		if _, ok := ids[keys[i]]; !ok {
			out = append(out, msg)
		}
	}
	return out, nil
}

func (f *mediaFetcher) page(ctx context.Context, peer string, messages []*tg.Message) error {
	if len(messages) == 0 {
		return nil
	}
	keys, ids, err := f.archived(ctx, peer, messages)
	if err != nil {
		return err
	}
	for i, msg := range messages {
		if id, ok := ids[keys[i]]; ok {
			if err := f.message(ctx, id, msg); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *mediaFetcher) slot(ctx context.Context, messageID int64, key string) (*store.AttachmentRef, error) {
	refs, err := f.st.MessageMIMEAttachmentsContext(ctx, messageID)
	if err != nil {
		return nil, storageError(err)
	}
	for i := range refs {
		if refs[i].SourcePartKey == key {
			return &refs[i], nil
		}
	}
	return nil, nil
}

// message downloads the media of one stored message into its slot.
func (f *mediaFetcher) message(ctx context.Context, messageID int64, msg *tg.Message) error {
	pm := pendingMedia(msg.Media)
	if pm == nil {
		return nil
	}
	ref, err := f.slot(ctx, messageID, pm.Slot)
	if err != nil || ref == nil || ref.ContentHash != "" || ref.State != "" {
		return err
	}
	file, ok := mediaFile(msg.Media)
	if !ok {
		return f.write(ctx, messageID, ref, attachmentpolicy.StateUnavailable, attachmentpolicy.SkipSourceUnavailable)
	}
	if reason := f.policy.Evaluate(attachmentpolicy.Conversation{}, file.size); reason != "" {
		if reason == attachmentpolicy.SkipSizeCap {
			ref.Size = attachmentpolicy.OversizeMarkerSize(f.maxBytes(), file.size)
		}
		return f.write(ctx, messageID, ref, attachmentpolicy.StateSkipped, reason)
	}
	storagePath, hash, size, err := f.store(ctx, file)
	switch {
	case errors.Is(err, export.ErrAttachmentTooLarge):
		ref.Size = attachmentpolicy.OversizeMarkerSize(f.maxBytes(), f.maxBytes()+1)
		return f.write(ctx, messageID, ref, attachmentpolicy.StateSkipped, attachmentpolicy.SkipSizeCap)
	case err != nil:
		if err := fatalMediaError(ctx, err); err != nil {
			return err
		}
		f.summary.MediaFailed++
		return f.write(ctx, messageID, ref, attachmentpolicy.StateFailed, attachmentpolicy.SkipFetchFailure)
	}
	ref.StoragePath, ref.ContentHash, ref.Size = storagePath, hash, int(size)
	if err := f.write(ctx, messageID, ref, attachmentpolicy.StateStored, ""); err != nil {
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

func (f *mediaFetcher) write(ctx context.Context, messageID int64, ref *store.AttachmentRef, state attachmentpolicy.DownloadState, reason attachmentpolicy.SkipReason) error {
	ref.State, ref.SkipReason = state, reason
	return storageError(f.st.UpsertAttachmentRecordWithStats(ctx, messageID, store.AttachmentWrite{
		Filename: ref.Filename, MIMEType: ref.MimeType, StoragePath: ref.StoragePath, ContentHash: ref.ContentHash,
		Size: int64(ref.Size), SourceAttachmentID: ref.SourceAttachmentID, MediaType: ref.MediaType,
		Width: ref.Width, Height: ref.Height, DurationMS: ref.DurationMS, Metadata: ref.Metadata,
		Role: ref.Role, RoleSource: ref.RoleSource, SourcePartKey: ref.SourcePartKey, ContentID: ref.ContentID,
		State: state, SkipReason: reason,
	}, false))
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
	escape := strings.NewReplacer(`\`, `\\`, ",", `\,`, ";", `\;`, "\n", `\n`, "\r", "")
	first, last := escape.Replace(m.FirstName), escape.Replace(m.LastName)
	var b strings.Builder
	b.WriteString("BEGIN:VCARD\r\nVERSION:3.0\r\n")
	fmt.Fprintf(&b, "N:%s;%s;;;\r\n", last, first)
	fmt.Fprintf(&b, "FN:%s\r\n", strings.TrimSpace(first+" "+last))
	if m.PhoneNumber != "" {
		fmt.Fprintf(&b, "TEL:%s\r\n", escape.Replace(m.PhoneNumber))
	}
	b.WriteString("END:VCARD\r\n")
	return []byte(b.String())
}

// store streams a file into the attachment store, capped at the size limit.
func (f *mediaFetcher) store(ctx context.Context, file telegramFile) (string, string, int64, error) {
	limit := f.maxBytes()
	if file.location == nil {
		path, hash, size, err := export.StoreAttachmentStream(ctx, f.dir, bytes.NewReader(file.data), limit)
		if err != nil && !errors.Is(err, export.ErrAttachmentTooLarge) {
			err = fmt.Errorf("%w: %w", ErrMediaStorage, err)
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
		return "", "", 0, fmt.Errorf("%w: %w", ErrMediaStorage, err)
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
