package telegramsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/store"
)

const (
	photoID    = 501
	documentID = 502
)

func newFakeMediaServer(messages ...tg.MessageClass) *fakeHistoryServer {
	slices.Reverse(messages)
	return &fakeHistoryServer{messages: messages, topID: messages[0].GetID(), files: map[int64][]byte{}, fileErr: map[int64]error{}}
}

func (f *fakeHistoryServer) client(t *testing.T) *tg.Client {
	t.Helper()
	return tg.NewClient(chain(f.invoker(t), readOnly(syncReadOnlyMethods)))
}

func (f *fakeHistoryServer) getFile(t *testing.T, req *tg.UploadGetFileRequest) (bin.Encoder, error) {
	t.Helper()
	f.getFiles++
	var id int64
	switch loc := req.Location.(type) {
	case *tg.InputPhotoFileLocation:
		assert.Equal(t, "y", loc.ThumbSize)
		id = loc.ID
	case *tg.InputDocumentFileLocation:
		if f.documentRef != nil && !bytes.Equal(loc.FileReference, f.documentRef) {
			return nil, fmt.Errorf("get document: %w", tgerr.New(400, "FILE_REFERENCE_EXPIRED"))
		}
		assert.Empty(t, loc.ThumbSize)
		id = loc.ID
	}
	if f.onFile != nil {
		f.onFile(id)
	}
	if err := f.fileErr[id]; err != nil {
		return nil, err
	}
	data := f.files[id]
	start := min(int(req.Offset), len(data))
	end := min(start+req.Limit, len(data))
	return &tg.UploadFile{Type: &tg.StorageFilePartial{}, Bytes: data[start:end]}, nil
}

func mediaMessage(id int, media tg.MessageMediaClass) *tg.Message {
	return &tg.Message{ID: id, PeerID: &tg.PeerUser{UserID: 11}, FromID: &tg.PeerUser{UserID: 11},
		Date: int(syncStart.Add(time.Duration(id) * time.Minute).Unix()), Media: media}
}

func photoMedia(size int) *tg.MessageMediaPhoto {
	return &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: photoID, AccessHash: 7, FileReference: []byte{1}, Sizes: []tg.PhotoSizeClass{
		&tg.PhotoSize{Type: "m", W: 320, H: 240, Size: 10},
		&tg.PhotoSizeProgressive{Type: "y", W: 1280, H: 960, Sizes: []int{100, size}},
		&tg.PhotoStrippedSize{Type: "i", Bytes: []byte{1}},
	}}}
}

func documentMedia(size int) *tg.MessageMediaDocument {
	return &tg.MessageMediaDocument{Document: &tg.Document{ID: documentID, AccessHash: 8, FileReference: []byte{2}, MimeType: "application/pdf", Size: int64(size),
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "report.pdf"}}}}
}

func mediaOptions(t *testing.T) SyncOptions {
	t.Helper()
	return SyncOptions{AttachmentsDir: t.TempDir(), MediaPolicy: attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeAll, MaxBytes: 1 << 20}}
}

func slotOfMessage(t *testing.T, st *store.Store, sourceID int64, key string) store.AttachmentRef {
	t.Helper()
	ids, err := st.MessageExistsBatchContext(t.Context(), sourceID, []string{key})
	require.NoError(t, err)
	refs, err := st.MessageMIMEAttachmentsContext(t.Context(), ids[key])
	require.NoError(t, err)
	require.Len(t, refs, 1)
	return refs[0]
}

func assertStored(t *testing.T, dir string, ref store.AttachmentRef, want []byte) {
	t.Helper()
	assert.Equal(t, attachmentpolicy.StateStored, ref.State)
	require.NotEmpty(t, ref.ContentHash)
	got, err := os.ReadFile(filepath.Join(dir, ref.StoragePath))
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestSyncDownloadsMediaOfNewMessages(t *testing.T) {
	st, sourceID := newSyncStore(t)
	photo := bytes.Repeat([]byte("p"), 700<<10)
	server := newFakeMediaServer(mediaMessage(1, photoMedia(len(photo))), mediaMessage(2, documentMedia(5)),
		mediaMessage(3, &tg.MessageMediaContact{FirstName: "Ada", LastName: "Lovelace", PhoneNumber: "+15550100"}))
	server.files[photoID] = photo
	server.files[documentID] = []byte("%PDF-")
	opts := mediaOptions(t)
	before, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(t, err)

	summary, err := Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)

	assert.Equal(t, int64(3), summary.MediaDownloaded)
	assertStored(t, opts.AttachmentsDir, slotOfMessage(t, st, sourceID, "user11:1"), photo)
	doc := slotOfMessage(t, st, sourceID, "user11:2")
	assertStored(t, opts.AttachmentsDir, doc, []byte("%PDF-"))
	assert.Equal(t, "report.pdf", doc.Filename)
	assertStored(t, opts.AttachmentsDir, slotOfMessage(t, st, sourceID, "user11:3"),
		[]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nN:Lovelace;Ada;;;\r\nFN:Ada Lovelace\r\nTEL:+15550100\r\nEND:VCARD\r\n"))
	after, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before, after, "media of new messages does not invalidate the cache")
}

func TestSyncNoMediaMarksSlotsSkipped(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(mediaMessage(1, documentMedia(5)))
	opts := mediaOptions(t)
	opts.NoMedia = true

	summary, err := Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)
	assert.Zero(t, summary.MediaDownloaded)
	assert.Zero(t, server.getFiles)
	doc := slotOfMessage(t, st, sourceID, "user11:1")
	assert.Equal(t, attachmentpolicy.StateSkipped, doc.State)
	assert.Equal(t, attachmentpolicy.SkipAccountPolicy, doc.SkipReason)
}

func TestSyncSkipsMediaOverSizeLimit(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(mediaMessage(1, documentMedia(2<<20)), mediaMessage(2, photoMedia(4)))
	server.files[photoID] = []byte("jpeg")
	opts := mediaOptions(t)

	summary, err := Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MediaDownloaded)
	doc := slotOfMessage(t, st, sourceID, "user11:1")
	assert.Equal(t, attachmentpolicy.StateSkipped, doc.State)
	assert.Equal(t, attachmentpolicy.SkipSizeCap, doc.SkipReason)
	assert.Equal(t, 2<<20, doc.Size)
	assert.Equal(t, 1, server.getFiles)
}

func TestSyncSkipsMediaThatStreamsOverSizeLimit(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(mediaMessage(1, documentMedia(5)), mediaMessage(2, photoMedia(4)))
	server.files[documentID] = []byte("ddddddddd")
	server.files[photoID] = []byte("jpeg")
	opts := mediaOptions(t)
	opts.MediaPolicy.MaxBytes = 8

	summary, err := Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MediaDownloaded)
	doc := slotOfMessage(t, st, sourceID, "user11:1")
	assert.Equal(t, attachmentpolicy.StateSkipped, doc.State)
	assert.Equal(t, attachmentpolicy.SkipSizeCap, doc.SkipReason)
	assert.Empty(t, doc.ContentHash)
	assertStored(t, opts.AttachmentsDir, slotOfMessage(t, st, sourceID, "user11:2"), []byte("jpeg"))
}

func TestSyncDisabledMediaMarksSlotsSkipped(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(mediaMessage(1, photoMedia(4)))
	opts := mediaOptions(t)
	opts.MediaPolicy.DisabledReason = attachmentpolicy.SkipPolicyScope

	_, err := Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)
	photo := slotOfMessage(t, st, sourceID, "user11:1")
	assert.Equal(t, attachmentpolicy.StateSkipped, photo.State)
	assert.Equal(t, attachmentpolicy.SkipPolicyScope, photo.SkipReason)
	assert.Zero(t, server.getFiles)
}

func TestSyncMarksFailedMediaAndContinues(t *testing.T) {
	st, sourceID := newSyncStore(t)
	var messages []tg.MessageClass
	for id := 1; id <= 3; id++ {
		doc := documentMedia(5)
		d, ok := doc.Document.(*tg.Document)
		require.True(t, ok)
		d.ID = int64(600 + id)
		messages = append(messages, mediaMessage(id, doc))
	}
	server := newFakeMediaServer(messages...)
	server.fileErr[601] = tgerr.New(400, "FILE_ID_INVALID")
	server.fileErr[602] = tgerr.New(500, "INTERNAL")
	server.files[603] = []byte("%PDF-")
	opts := mediaOptions(t)

	summary, err := Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.MediaFailed)
	status, errorsCount := lastSyncRun(t, st, sourceID)
	assert.Equal(t, "completed", status)
	assert.Equal(t, 2, errorsCount)
	assert.Equal(t, int64(1), summary.MediaDownloaded)
	for _, key := range []string{"user11:1", "user11:2"} {
		ref := slotOfMessage(t, st, sourceID, key)
		assert.Equal(t, attachmentpolicy.StateFailed, ref.State)
		assert.Equal(t, attachmentpolicy.SkipFetchFailure, ref.SkipReason)
	}
	assertStored(t, opts.AttachmentsDir, slotOfMessage(t, st, sourceID, "user11:3"), []byte("%PDF-"))
}

func TestSyncIgnoresReplacementMediaOnResume(t *testing.T) {
	st, sourceID := newSyncStore(t)
	opts := mediaOptions(t)
	server := newFakeMediaServer(mediaMessage(1, documentMedia(5)), mediaMessage(2, photoMedia(4)))
	server.fileErr[photoID] = tgerr.New(400, "FILE_ID_INVALID")
	server.fileErr[documentID] = tgerr.New(420, "FLOOD_WAIT_3600")
	summary, err := Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)
	require.NotNil(t, summary.Paused)
	failed := slotOfMessage(t, st, sourceID, "user11:2")
	require.Equal(t, attachmentpolicy.StateFailed, failed.State)

	refreshed := documentMedia(5)
	doc, ok := refreshed.Document.(*tg.Document)
	require.True(t, ok)
	doc.FileReference = []byte{3}
	server = newFakeMediaServer(mediaMessage(1, refreshed), mediaMessage(2, documentMedia(5)))
	server.documentRef = doc.FileReference
	server.files[documentID] = []byte("%PDF-")
	_, err = Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)
	assert.Equal(t, 1, server.getFiles)
	assert.Equal(t, failed, slotOfMessage(t, st, sourceID, "user11:2"))
	assertStored(t, opts.AttachmentsDir, slotOfMessage(t, st, sourceID, "user11:1"), server.files[documentID])
}

func TestSyncNoMediaSkipsPendingDownloadOnResume(t *testing.T) {
	st, sourceID := newSyncStore(t)
	opts := mediaOptions(t)
	server := newFakeMediaServer(mediaMessage(1, documentMedia(5)))
	server.fileErr[documentID] = tgerr.New(420, "FLOOD_WAIT_3600")
	summary, err := Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)
	require.NotNil(t, summary.Paused)

	opts.NoMedia = true
	server = newFakeMediaServer(mediaMessage(1, documentMedia(5)))
	_, err = Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)
	assert.Zero(t, server.getFiles)
	doc := slotOfMessage(t, st, sourceID, "user11:1")
	assert.Equal(t, attachmentpolicy.StateSkipped, doc.State)
	assert.Equal(t, attachmentpolicy.SkipAccountPolicy, doc.SkipReason)
}

func TestSyncIgnoresReplacedDocumentOnResume(t *testing.T) {
	st, sourceID := newSyncStore(t)
	opts := mediaOptions(t)
	server := newFakeMediaServer(mediaMessage(1, documentMedia(5)))
	server.fileErr[documentID] = tgerr.New(420, "FLOOD_WAIT_3600")
	summary, err := Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)
	require.NotNil(t, summary.Paused)
	pending := slotOfMessage(t, st, sourceID, "user11:1")

	replacement := documentMedia(5)
	doc, ok := replacement.Document.(*tg.Document)
	require.True(t, ok)
	doc.ID = documentID + 1
	server = newFakeMediaServer(mediaMessage(1, replacement))
	server.files[documentID+1] = []byte("other")
	_, err = Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)
	assert.Zero(t, server.getFiles)
	assert.Equal(t, pending, slotOfMessage(t, st, sourceID, "user11:1"))
}

// A run can stop anywhere in a page. The next run has to fetch the media that
// is still missing, and nothing twice.
func TestSyncResumesMediaOfAStoppedPage(t *testing.T) {
	for _, tt := range []struct {
		name string
		stop func(server *fakeHistoryServer, blocker string, cancel context.CancelFunc)
		want func(t *testing.T, summary *SyncSummary, err error)
		// counted is the conversation's message count after the stopped run.
		// Only a canceled run leaves it to the next one.
		counted    int
		photoState attachmentpolicy.DownloadState
	}{
		{
			name:       "flood wait",
			photoState: attachmentpolicy.StateFailed,
			stop: func(server *fakeHistoryServer, _ string, _ context.CancelFunc) {
				server.fileErr[photoID] = tgerr.New(400, "FILE_ID_INVALID")
				server.fileErr[documentID] = tgerr.New(420, "FLOOD_WAIT_3600")
			},
			want: func(t *testing.T, summary *SyncSummary, err error) {
				t.Helper()
				require.NoError(t, err)
				require.NotNil(t, summary.Paused)
				assert.Equal(t, time.Hour, summary.Paused.Wait)
			},
			counted: 2,
		},
		{
			name:       "connection dropped",
			photoState: attachmentpolicy.StateStored,
			stop: func(server *fakeHistoryServer, _ string, _ context.CancelFunc) {
				server.fileErr[documentID] = context.Canceled
			},
			want: func(t *testing.T, summary *SyncSummary, err error) {
				t.Helper()
				require.ErrorContains(t, err, context.Canceled.Error())
				assert.Zero(t, summary.MediaFailed)
			},
			counted: 2,
		},
		{
			name:       "canceled",
			photoState: attachmentpolicy.StateStored,
			stop: func(server *fakeHistoryServer, _ string, cancel context.CancelFunc) {
				server.onFile = func(id int64) {
					if id == documentID {
						cancel()
					}
				}
			},
			want: func(t *testing.T, _ *SyncSummary, err error) {
				t.Helper()
				require.ErrorIs(t, err, context.Canceled)
			},
		},
		{
			name:       "attachment storage fails",
			photoState: attachmentpolicy.StateStored,
			// A file sits where the folder for the document's hash has to go.
			stop: func(_ *fakeHistoryServer, blocker string, _ context.CancelFunc) {
				require.NoError(t, os.WriteFile(blocker, nil, 0o600))
			},
			want: func(t *testing.T, _ *SyncSummary, err error) {
				t.Helper()
				require.ErrorIs(t, err, errStoreMedia)
			},
			counted: 2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st, sourceID := newSyncStore(t)
			// A page is read newest first, so the photo is attempted before the document stops the run.
			server := newFakeMediaServer(mediaMessage(1, documentMedia(5)), mediaMessage(2, photoMedia(4)))
			server.files[photoID] = []byte("jpeg")
			server.files[documentID] = []byte("%PDF-")
			opts := mediaOptions(t)
			blocker := filepath.Join(opts.AttachmentsDir, fmt.Sprintf("%x", sha256.Sum256(server.files[documentID]))[:2])
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tt.stop(server, blocker, cancel)

			summary, err := Sync(ctx, server.client(t), st, sourceID, opts)
			tt.want(t, summary, err)
			assert.Equal(t, int64(2), summary.MessagesAdded)
			assert.Equal(t, tt.photoState, slotOfMessage(t, st, sourceID, "user11:2").State)
			assert.Empty(t, slotOfMessage(t, st, sourceID, "user11:1").ContentHash)
			var counted int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT message_count FROM conversations WHERE source_id = ?"), sourceID).Scan(&counted))
			assert.Equal(t, tt.counted, counted)

			server.fileErr, server.onFile, server.getFiles = map[int64]error{}, nil, 0
			if err := os.Remove(blocker); !errors.Is(err, fs.ErrNotExist) {
				require.NoError(t, err)
			}
			before, err := st.DerivedDataRevisionContext(t.Context())
			require.NoError(t, err)
			summary, err = Sync(t.Context(), server.client(t), st, sourceID, opts)
			require.NoError(t, err)

			assert.Zero(t, summary.MessagesAdded)
			assert.Equal(t, int64(1), summary.MediaDownloaded)
			assert.Equal(t, 1, server.getFiles, "only the unfinished document is requested")
			assert.Equal(t, tt.photoState, slotOfMessage(t, st, sourceID, "user11:2").State)
			assertStored(t, opts.AttachmentsDir, slotOfMessage(t, st, sourceID, "user11:1"), []byte("%PDF-"))
			after, err := st.DerivedDataRevisionContext(t.Context())
			require.NoError(t, err)
			assert.Greater(t, after, before, "cached views learn about media of a message they already hold")
		})
	}
}

func TestSyncLeavesDisappearingMediaAlone(t *testing.T) {
	st, sourceID := newSyncStore(t)
	photo, document := photoMedia(4), documentMedia(5)
	photo.SetTTLSeconds(0x7FFFFFFF) // view once
	document.SetTTLSeconds(30)
	server := newFakeMediaServer(mediaMessage(1, photo), mediaMessage(2, document))

	_, err := Sync(t.Context(), server.client(t), st, sourceID, mediaOptions(t))

	require.NoError(t, err)
	assert.Zero(t, server.getFiles)
	for _, key := range []string{"user11:1", "user11:2"} {
		assert.Equal(t, attachmentpolicy.StateUnavailable, slotOfMessage(t, st, sourceID, key).State)
	}
}

// Near the deadline the rate limiter refuses a request at once but keeps its
// reservation. A retry loop would push every later request further back.
func TestDownloadDeadlineDoesNotDelayLaterRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		part := make([]byte, 512<<10)
		api := tg.NewClient(chain(tgmock.Invoker(func(bin.Encoder) (bin.Encoder, error) {
			return &tg.UploadFile{Type: &tg.StorageFilePartial{}, Bytes: part}, nil
		}), middlewares(false)...))
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()

		_, err := downloader.NewDownloader().Download(boundedClient{api}, &tg.InputDocumentFileLocation{}).Stream(ctx, io.Discard)
		require.Error(t, err)

		start := time.Now()
		_, err = api.UploadGetFile(t.Context(), &tg.UploadGetFileRequest{Location: &tg.InputDocumentFileLocation{}, Limit: len(part)})
		require.NoError(t, err)
		assert.LessOrEqual(t, time.Since(start), 3*time.Second)
	})
}

func TestLargestPhotoSize(t *testing.T) {
	photo, ok := photoMedia(900).Photo.(*tg.Photo)
	require.True(t, ok)
	size, kind := largestPhotoSize(photo.Sizes)
	assert.Equal(t, int64(900), size)
	assert.Equal(t, "y", kind)
	_, kind = largestPhotoSize([]tg.PhotoSizeClass{&tg.PhotoStrippedSize{Type: "i"}})
	assert.Empty(t, kind)
}

func TestContactVCardEscapesValues(t *testing.T) {
	got := string(contactVCard(&tg.MessageMediaContact{FirstName: "A;B", LastName: "C,D"}))
	assert.Contains(t, got, `N:C\,D;A\;B;;;`)
	assert.NotContains(t, got, "TEL:")
}

func TestSyncMarksShortDownloadFailed(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(mediaMessage(1, documentMedia(500)))
	server.files[documentID] = []byte("%PDF-")
	opts := mediaOptions(t)

	summary, err := Sync(t.Context(), server.client(t), st, sourceID, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MediaFailed)
	assert.Equal(t, attachmentpolicy.StateFailed, slotOfMessage(t, st, sourceID, "user11:1").State)
	var files int
	require.NoError(t, filepath.WalkDir(opts.AttachmentsDir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			files++
		}
		return err
	}))
	assert.Zero(t, files)
}

func lastSyncRun(t *testing.T, st *store.Store, sourceID int64) (string, int) {
	t.Helper()
	var status string
	var errorsCount int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT status, errors_count FROM sync_runs WHERE source_id = ? ORDER BY id DESC LIMIT 1"), sourceID).Scan(&status, &errorsCount))
	return status, errorsCount
}

func TestPendingMediaNamesUnnamedFiles(t *testing.T) {
	date := int(time.Date(2026, 12, 9, 14, 30, 5, 0, time.UTC).Unix())
	doc := func(mimeType string, attrs ...tg.DocumentAttributeClass) *tg.MessageMediaDocument {
		return &tg.MessageMediaDocument{Document: &tg.Document{ID: documentID, MimeType: mimeType, Attributes: attrs}}
	}
	tests := []struct {
		name  string
		media tg.MessageMediaClass
		want  string
	}{
		{"photo", photoMedia(4), "photo_812@09-12-2026_14-30-05.jpg"},
		{"voice", doc("audio/ogg", &tg.DocumentAttributeAudio{Voice: true}), "voice_message_812@09-12-2026_14-30-05.ogg"},
		{"round video", doc("video/mp4", &tg.DocumentAttributeVideo{RoundMessage: true}), "round_video_message_812@09-12-2026_14-30-05.mp4"},
		{"sticker", doc("image/webp", &tg.DocumentAttributeSticker{}), "sticker_812@09-12-2026_14-30-05.webp"},
		{"contact", &tg.MessageMediaContact{FirstName: "Ada"}, "contact_812@09-12-2026_14-30-05.vcf"},
		{"named file", documentMedia(5), "report.pdf"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pm := pendingMedia(&tg.Message{ID: 812, Date: date, Media: tt.media})
			require.NotNil(t, pm)
			assert.Equal(t, tt.want, pm.Filename)
		})
	}
}
